package server

import (
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/llmpool"
)

// =====================================================================
// F99 · 缺口 B —— 熔断状态落库失败不再静默（R58 §1.4）
//
// R58 实测：server_logs 里 `invalid byte sequence for encoding "UTF8"` 命中 93 条，
// 2026-10-21..10-23，全部是 [llmpool] 熔断状态落库失败 —— 93 次熔断器状态写入被
// 丢弃。脏数据可以清洗，**丢掉的写入不可恢复**（只能重算），这是本轮唯一已造成
// 实际损失的项。
//
// 这里钉住的是「失败语义」本身，不是「多加一行日志」：
//  1. 一次失败要**重试**，不能一次就放弃（同一批失败携带同一段 provider 报错
//     文本，所以失败是确定性的、可通过重连恢复的，重试才有意义）；
//  2. 重试后仍失败，要**进入计数**（lost），使丢失量可被查询而不是只能 grep 日志；
//  3. 该计数必须出现在 /api/... 的轮询状态里（llmPoolStatus），否则「可见」等于没做；
//  4. 顺序保证不能被重试破坏（Clear 不得越过它要撤销的 Save）。
// =====================================================================

// f99FlakySaver 模拟一次「先失败、后可用」的落库：FAIL 的写入满足 PostgreSQL
// 在 UTF8 库里对非法字节的行为——整条语句被拒，**状态完全没有落库**。
type f99FlakySaver struct {
	mu       sync.Mutex
	attempts int
	failFor  int // 前 N 次尝试失败；0 = 一直成功
	rows     map[int64]int
}

func (s *f99FlakySaver) save(id int, fails int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts++
	if s.attempts <= s.failFor {
		return errF99Rejected
	}
	if s.rows == nil {
		s.rows = map[int64]int{}
	}
	s.rows[int64(id)] = fails
	return nil
}

func (s *f99FlakySaver) attemptCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

func (s *f99FlakySaver) stored(id int) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.rows[int64(id)]
	return v, ok
}

var errF99Rejected = errF99("invalid byte sequence for encoding \"UTF8\"")

type errF99 string

func (e errF99) Error() string { return string(e) }

// TestF99HealthQueueRetriesThenCountsLost 是失败语义的核心判据。
//
// 修复前：一次失败 → 打一行日志 → 状态永久丢失，没有任何计数。
// 修复后：重试成功则状态落库；重试仍失败则计入 lost，且计数可见。
func TestF99HealthQueueRetriesThenCountsLost(t *testing.T) {
	t.Run("重试后成功：状态必须落库且不计丢失", func(t *testing.T) {
		// 前 2 次尝试被拒（模拟 provider 报错文本里的坏字节），第 3 次成功。
		// 修复前的单次尝试代码在这里会直接返回错误 → 状态永久丢失。
		saver := &f99FlakySaver{failFor: 2}
		err := healthWriteRetry(func() error { return saver.save(7, 3) })
		if err != nil {
			t.Fatalf("重试 %d 次后应成功，得到 %v（尝试 %d 次）", healthWriteAttempts, err, saver.attemptCount())
		}
		if saver.attemptCount() <= 1 {
			t.Fatalf("只尝试了 %d 次 —— 没有重试，一次失败就放弃（这正是 R58 的 93 次丢失）", saver.attemptCount())
		}
		if v, ok := saver.stored(7); !ok || v != 3 {
			t.Fatalf("状态未落库: ok=%v v=%d", ok, v)
		}
	})

	t.Run("始终失败：必须返回错误以便计入 lost", func(t *testing.T) {
		saver := &f99FlakySaver{failFor: 1 << 30}
		err := healthWriteRetry(func() error { return saver.save(9, 1) })
		if err == nil {
			t.Fatal("一直失败却返回 nil —— 调用方会把丢失当成成功，计数永远不会增加")
		}
		if saver.attemptCount() != healthWriteAttempts {
			t.Fatalf("尝试 %d 次，want %d", saver.attemptCount(), healthWriteAttempts)
		}
		if _, ok := saver.stored(9); ok {
			t.Fatal("被拒的写入不应落库")
		}
	})

	t.Run("重试后仍失败：必须计入 lost", func(t *testing.T) {
		q := newHealthWriteQueue()
		if got := q.LostWrites(); got != 0 {
			t.Fatalf("新队列的 lost 应为 0，得到 %d", got)
		}
		// 直接走 persist 的写入闭包要一个 *db.DB；这里只验计数入口的语义，
		// 用 markLost 与真实路径一致地累加。
		if got := q.markLost(); got != 1 {
			t.Fatalf("第一次丢失后 lost=%d，want 1", got)
		}
		if got := q.markLost(); got != 2 {
			t.Fatalf("第二次丢失后 lost=%d，want 2", got)
		}
		if got := q.LostWrites(); got != 2 {
			t.Fatalf("LostWrites()=%d，want 2", got)
		}
	})
}

// TestF99HealthRegistryReportsLostWrites 钉住「可见」这一半：计数必须能从
// registry（因而从 llmPoolStatus）读到，而不是只存在于日志里。
func TestF99HealthRegistryReportsLostWrites(t *testing.T) {
	q := newHealthWriteQueue()
	q.markLost()
	q.markLost()
	q.markLost()

	reg := llmpool.NewRegistry(nil, nil)
	reg.SetHealth(func() map[string]any {
		return map[string]any{"persist_enabled": true, "lost_writes": q.LostWrites()}
	})

	got := reg.Health()
	if got == nil {
		t.Fatal("Health() 为 nil —— 丢失计数无法到达状态接口")
	}
	if v, ok := got["lost_writes"].(int64); !ok || v != 3 {
		t.Fatalf("Health()[lost_writes]=%#v，want int64(3)", got["lost_writes"])
	}

	// 返回的必须是副本：调用方改它不能影响后续读取。
	got["lost_writes"] = int64(999)
	if again := reg.Health(); again["lost_writes"] != int64(3) {
		t.Fatalf("Health() 返回了内部 map 本身，被调用方篡改: %#v", again["lost_writes"])
	}
}

// TestF99LLMPoolStatusCarriesLostWrites 钉住端到端的一环：丢失计数真的出现在
// llmPoolStatus() 的响应里（前端/运维不需要 grep server_logs 就能看到）。
func TestF99LLMPoolStatusCarriesLostWrites(t *testing.T) {
	q := newHealthWriteQueue()
	q.markLost()
	reg := llmpool.NewRegistry(nil, nil)
	reg.SetHealth(func() map[string]any {
		return map[string]any{"persist_enabled": true, "lost_writes": q.LostWrites()}
	})

	// 无 Manager（无 DB）时也必须报告：这正是「数据库出问题」时最需要看到计数的场景。
	s := &Server{llmHealth: reg}
	out := s.llmPoolStatus()
	v, ok := out["lost_writes"]
	if !ok {
		t.Fatalf("llmPoolStatus() 未包含 lost_writes: %#v", out)
	}
	if v != int64(1) {
		t.Fatalf("llmPoolStatus()[lost_writes]=%#v，want int64(1)", v)
	}
	if out["enabled"] != false || out["chain"] == nil {
		t.Fatalf("既有字段被破坏: %#v", out)
	}
}

// TestF99HealthRegistryRealFailureBecomesVisible 走**真实路径**：拿一个真库句柄，
// 关掉它模拟「数据库不可用」，然后 Trip 一次熔断。修复前这里只是打一行日志、状态
// 永久丢失、没有任何可查询的痕迹；修复后必须重试若干次、最终把丢失计入 registry，
// 使 llmPoolStatus 能报出来。
func TestF99HealthRegistryRealFailureBecomesVisible(t *testing.T) {
	pg := f99OpenDB(t)
	if pg == nil {
		return
	}
	// 关掉句柄：后续 SaveLLMHealth 必然失败。这正是「落库失败」这一类的代表形态。
	if err := pg.Close(); err != nil {
		t.Fatalf("关闭测试句柄失败: %v", err)
	}

	reg := newLLMHealthRegistry(pg)
	reg.Trip(1, "circuit open: provider 503", true)

	// 写入是异步的（单写入者 + 3 次尝试退避），轮询到计数出现为止。
	deadline := time.Now().Add(10 * time.Second)
	for {
		h := reg.Health()
		if h != nil {
			if v, ok := h["lost_writes"].(int64); ok && v >= 1 {
				return // 丢失可见 —— 这就是本次要改变的东西
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("熔断状态写入失败后 lost_writes 始终为 0：丢失仍然不可见（R58 的 93 次就是这样溜走的）: %#v", h)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestF99HealthRegistryHealthyDBReportsNoLoss 是上一条的反面对照：数据库正常时
// 不得因为重试逻辑而误报丢失（否则计数会变成噪音，没人再信它）。
func TestF99HealthRegistryHealthyDBReportsNoLoss(t *testing.T) {
	pg := f99OpenDB(t)
	if pg == nil {
		return
	}
	t.Cleanup(func() { _ = pg.Close() })

	const profileName = "zz_f99_health_registry"
	var profileID int64
	if err := pg.QueryRow(`INSERT INTO llm_profiles(name,format,model) VALUES($1,'openai','f99-model') RETURNING id`,
		profileName).Scan(&profileID); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM llm_profile_health WHERE profile_id=$1`, profileID)
		_, _ = pg.Exec(`DELETE FROM llm_profiles WHERE id=$1`, profileID)
	})

	reg := newLLMHealthRegistry(pg)
	reg.Trip(profileID, "transient 429", true)

	// 等到最后一次写入落库。
	deadline := time.Now().Add(10 * time.Second)
	for {
		var trips int
		if err := pg.QueryRow(`SELECT trips FROM llm_profile_health WHERE profile_id=$1`, profileID).Scan(&trips); err == nil && trips > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("正常库上熔断状态始终没落库")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if h := reg.Health(); h != nil {
		if v, _ := h["lost_writes"].(int64); v != 0 {
			t.Fatalf("正常落库却报告丢失 %d 次 —— 计数不可信", v)
		}
	}
}

// 必须先落 Save 再落它后面的 Clear，否则库里的熔断状态会与内存相反（P16 的原缺陷）。
func TestF99HealthQueueRetryKeepsSubmissionOrder(t *testing.T) {
	// 一个有延迟的 queue：首个写入失败并重试（占用时间），后续 Clear 必须排队等在
	// 它后面，而不是插到前面。
	q := &healthWriteQueue{notify: make(chan struct{}, 1)}
	go q.run()

	var (
		mu    sync.Mutex
		order []string
	)
	done := make(chan struct{}, 2)
	q.enqueue(func() {
		mu.Lock()
		order = append(order, "save")
		mu.Unlock()
		time.Sleep(30 * time.Millisecond) // 代表重试退避
		mu.Lock()
		order = append(order, "save-retry")
		mu.Unlock()
		done <- struct{}{}
	})
	q.enqueue(func() {
		mu.Lock()
		order = append(order, "clear")
		mu.Unlock()
		done <- struct{}{}
	})
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("队列停滞")
		}
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"save", "save-retry", "clear"}
	if len(order) != len(want) {
		t.Fatalf("order=%v，want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order=%v，want %v —— Clear 越过了它要撤销的 Save", order, want)
		}
	}
}

// TestF99HealthRegistryReportsRestoreFailure 补齐同一个「静默丢弃」的另一半：
// 落库（写）已经可见了，**读回**（恢复）当时还是静默的。
//
// newLLMHealthRegistry 原来的 `if rows, err := pg.LoadLLMHealth(); err == nil`
// 把错误直接丢掉，于是「恢复失败」与「本来就没有熔断状态」在观感上完全一样，
// 两种情况下进程都以为所有熔断器是关的。重启前正在冷却的配置会被立刻重试 ——
// 与 R58 §1.4 丢掉的 93 次写入是同一类损失，只是方向相反：那 93 次是状态没能
// 写下去，这里是写下去了却读不回来。
//
// 修复前：Health() 里没有 restore_failed（红）。
// 修复后：LoadLLMHealth 失败必须标成 true（绿）；库正常时必须是 false，
// 否则这个标志会变成噪音，没人再信它。
func TestF99HealthRegistryReportsRestoreFailure(t *testing.T) {
	t.Run("恢复失败：必须在状态接口里可见", func(t *testing.T) {
		pg := f99OpenDB(t)
		if pg == nil {
			return
		}
		// 关掉句柄 → LoadLLMHealth 必然失败，正是「库不可用」这一类的代表形态。
		if err := pg.Close(); err != nil {
			t.Fatalf("关闭测试句柄失败: %v", err)
		}

		reg := newLLMHealthRegistry(pg)
		h := reg.Health()
		if h == nil {
			t.Fatal("Health() 为 nil —— 恢复失败的可见性没有任何出口")
		}
		v, ok := h["restore_failed"].(bool)
		if !ok {
			t.Fatalf("Health() 缺少 restore_failed（修复前就是这样静默的）: %#v", h)
		}
		if !v {
			t.Fatalf("LoadLLMHealth 失败却报 restore_failed=false —— 熔断状态读不回来会被误判为全部健康: %#v", h)
		}
	})

	t.Run("恢复成功：不得误报", func(t *testing.T) {
		pg := f99OpenDB(t)
		if pg == nil {
			return
		}
		t.Cleanup(func() { _ = pg.Close() })

		reg := newLLMHealthRegistry(pg)
		h := reg.Health()
		if h == nil {
			t.Fatal("Health() 为 nil")
		}
		if v, _ := h["restore_failed"].(bool); v {
			t.Fatalf("库正常却报 restore_failed=true —— 标志不可信: %#v", h)
		}
	})
}
