package db

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/jackc/pgx/v5/pgconn"
)

// =====================================================================
// F275 · 本地磁盘溢出队列（spool）：PG 不可用时不主动丢弃数据
//
// R339 实测确证（PG 停机 52 分钟，17:14:37 → 18:06:04）artex 在应用层主动丢弃了
// 约 28 条本该落库的数据，而 PG 层零丢失（WAL / redo 完整）：
//
//	[activity]  丢弃活动记录        21 条  (thinking1 / tool_use4 / tool_result4 / usage1 / round5 / result6)
//	[toolusage] insert 失败          4 条
//	[llmusage]  insert 失败          3 条
//	[llmpool]   累计丢失 1 次写入
//
// 根因不是「重试次数不够」，而是**丢弃**这个动作本身：PG 真的不可用时，重试 3 次、
// 30 次还是 300 次都会失败，然后数据永久消失。正确做法是把「写意图」持久化到磁盘，
// PG 恢复后重放 —— 也就是本文件。
//
// 分层（哪些数据必须不丢）：
//   - 高价值 → 磁盘队列：activity（审计/审计价值、命令↔结果配对、终态 result 是无总结
//     投诉的来源）、tool_usage（账本）、llm_usage（计费）、llm_health（熔断窗口）。
//   - 低价值 → 保持丢弃：纯日志行（server/logsink.go 的环形缓冲，本来就有界丢弃语义）。
//
// 关键取舍与实现细节都写在下面的函数注释里。三条设计约束值得先记在这里：
//
//  1. **幂等**。重放可能与「PG 恢复后新写入的行」重复，也可能因为「提交成功但删除
//     片段前崩溃」而整段重放一遍。所有重放写入都先在一个事务里
//     `INSERT INTO spool_replay_key(key) ... ON CONFLICT DO NOTHING`，抢不到键就说明
//     这条已经被应用过，直接跳过。这样幂等性对业务表**零侵入**（不需要给 activity /
//     tool_usage / llm_usage 加唯一列），也不会因为「同一行写两次」产生重复数据。
//
//  2. **崩溃安全**。JSONL 追加写 + 每片段 fsync；崩溃只会留下可识别的半行，重放时
//     按「截断」跳过并点名，绝不会因为一行损坏堵住整个片段。
//
//  3. **有界**。磁盘总量上限（默认 500MB，ARTEX_DB_SPOOL_MAX_MB 可调）超限时丢弃
//     **最旧**片段并告警。丢弃最旧而不是最新：让最近的数据活下来严格优于把磁盘写满
//     连 artex 自己都起不来。
//
//  4. **按价值分级淘汰（F364）**。上面的「丢最旧」原先不区分条目类型，于是 F291
//     新增的 side_checkpoint（会话快照）会被 activity 挤掉 —— 而快照是**唯一副本**
//     （丢即整段子会话上下文不可恢复），activity 是可重建的探勘记录。R359/R355 的
//     存疑在真实数据上得到确证：生产 spool 里快照平均 641,945 B，activity 平均
//     502 B，相差 1278 倍。修法见 spoolCheckpointCapBytes / enforceCap 的注释：
//     快照有自有配额、超出时只淘汰快照自己，且淘汰必**点名快照**告警。
// =====================================================================

const (
	// spoolSubdir 是 spool 在 data/ 下的目录名。必须在 data/ 而不是 /tmp：
	// /tmp 会被系统清理，也不随安装目录迁移，重启后重放（场景③）就落空了。
	spoolSubdir = "spool"

	// spoolDefaultMaxBytes 是磁盘 spool 总容量上限（500MB）。artex 的行很小
	// （llm_usage / tool_usage 百字节级，activity 平均几 KB），500MB 足以容纳
	// 一次长时间停机的全量积压。
	spoolDefaultMaxBytes int64 = 500 << 20

	// 内存队列只在一个情形下存在：句柄没有 data 目录（部分单测）。它**不是**第一层
	// 缓存——见 deferWrite 的注释：把条目先放内存会让「进程重启」直接丢掉积压，
	// 而那正是最需要保住积压的时刻。生产路径一律直接落盘。
	spoolMemOnlyMax = 512

	// spoolMaxEntryBytes 限制单条序列化后的长度，防止一个病态的 activity detail
	// 让单行无界。
	spoolMaxEntryBytes = 8 << 20

	// spoolSegmentBytes 是单个片段的滚动阈值（8MB）。F282：数据一律**追加**到当前
	// 片段，满了才换新文件，于是文件数 ≈ 总字节 / 该阈值，而不再等于条数。
	// 8MB 的取舍：足够大以避免文件爆炸，又足够小以便单个片段重放完就能删掉（重放
	// 是按片段推进度，片段越小「已确认」的粒度越细，崩溃后重复重放的范围越小）。
	spoolSegmentBytes int64 = 8 << 20

	// spoolReplayInterval 是后台重放轮询间隔：PG 恢复后最迟这么久开始重放。
	spoolReplayInterval = 15 * time.Second

	// spoolReplayBatch 是单轮重放最多处理的条目数，避免长时间占用连接池。
	spoolReplayBatch = 200

	// spoolMaxTries 是一条数据以「非可用性」原因重放失败的上限，超过即隔离：
	// 一条永久非法（例如外键违反）的行不能把队列堵死。
	spoolMaxTries = 5

	// F364: side_checkpoint 的自有配额，占总容量上限的比例（2/5 = 40%）。
	//
	// 为什么是 40%：一个快照平均 641,945 B（生产实测），500MB 的 40% 是 200MB，
	// 约 320 个快照 —— 一次长时间停机里不可能攒出这么多（R357 实测一次 90s 停机
	// 只丢 15 个）。而 60% 留给 activity/tool_usage/llm_usage 的海量小行，
	// 它们才是「停机期间真的会写满」的那一类。
	//
	// 取比例而不是固定值：ARTEX_DB_SPOOL_MAX_MB 调小到 50MB 时，快照配额要跟着
	// 缩，否则 40MB 的快照配额在 50MB 总盘里等于没有上限可言。
	spoolCheckpointShareNum int64 = 2
	spoolCheckpointShareDen int64 = 5
)

// spool entry types. The string is persisted in the JSONL file, so it must stay
// stable across versions.
const (
	spoolTypActivity       = "activity"
	spoolTypToolUsage      = "tool_usage"
	spoolTypLLMUsage       = "llm_usage"
	spoolTypLLMHealth      = "llm_health"
	spoolTypLLMHealthClear = "llm_health_clear"
	// F291: side-question session checkpoints. R357 measured 15 snapshots
	// (task-14-exp-14-worker-i*, v7–17) permanently lost during one 90s outage:
	// their write is a connection failure like any other, but they had no spool
	// entry type, so server/side_questions.go's retry budget ran out and the
	// checkpoint was dropped. They are the most valuable rows in the batch — a
	// dropped checkpoint is the whole side conversation's context.
	spoolTypSideCheckpoint = "side_checkpoint"
)

// SpoolEntry is one deferred write: Typ selects the replay function, Key is the
// idempotency token, Payload is the serialized business row (opaque to the queue).
type SpoolEntry struct {
	Typ     string          `json:"typ"`
	Key     string          `json:"key"`
	Payload json.RawMessage `json:"payload"`
	At      time.Time       `json:"at"`
	// Tries counts failed replays for non-availability reasons, so a row that will
	// never be accepted is quarantined instead of blocking the queue forever.
	Tries int `json:"tries,omitempty"`
}

// spool payloads. Each wraps the business row with whatever the replay needs
// beyond the row itself (activity needs its exploration id).
type spoolActivityPayload struct {
	ExplorationID int64    `json:"exploration_id"`
	Activity      Activity `json:"activity"`
}

// spoolSideCheckpointPayload is the F291 side-question session checkpoint. The
// snapshot carries its own parent identity (Parent.Key()) and its (RunID,Version),
// so replay needs nothing beyond the value itself.
type spoolSideCheckpointPayload struct {
	Snapshot sidequestion.Snapshot `json:"snapshot"`
}

// SpoolStats is the observable state of the spool. Surfaced on the health/log
// endpoints so "how much did we defer" stops being invisible (the R339 lesson:
// invisible loss is not an acceptable design).
type SpoolStats struct {
	Dir     string `json:"dir"`
	Enabled bool   `json:"enabled"`
	// MemOnlyPending 仅在「没有 data 目录」的退化模式下非零：那份积压进程重启会丢。
	MemOnlyPending int   `json:"mem_only_pending"`
	DiskFiles      int   `json:"disk_files"`
	DiskBytes      int64 `json:"disk_bytes"`
	// PendingEntries 是「还压在磁盘上、尚未重放」的条目数（数行），F282 新增。
	// 之前 server/spool.go 拿 DiskFiles 当条数打日志，在「每条一个文件」的旧实现里
	// 恰好相等；改成滚动片段后两者不再相等，所以必须有一个真正的条目计数，
	// 否则「积压 N 条」这条运维日志本身就会说谎。
	PendingEntries int64 `json:"pending_entries"`
	Deferred       int64 `json:"deferred"` // 累计转入 spool 的条目数
	Replayed       int64 `json:"replayed"` // 累计成功重放条目数
	// Dropped 是因容量上限被丢弃的**条目**数（F282 起按条目计）。旧实现按被删的
	// 片段计，在一条目一文件时等价；滚动片段后一个片段含多条，按片段计会低报。
	Dropped int64 `json:"dropped"`
	// F364: Dropped 里有**多少条是 side_checkpoint（会话历史唯一副本）**。
	// 单列一个字段而不是从 Dropped 里减：上限淘汰掉的快照与普通条目是两种完全
	// 不同的事故，运维必须能区分「丢了 200 条 activity」（可重建）与
	// 「丢了 200 条快照」（不可恢复）。快照自有配额见 CheckpointCapBytes。
	DroppedCheckpoints int64 `json:"dropped_checkpoints"`
	// CheckpointCapBytes 是快照的自有配额（总上限的 40%）。快照只在这个配额内
	// 被淘汰，普通条目涨得再多也不会挤掉快照。
	CheckpointCapBytes int64  `json:"checkpoint_cap_bytes"`
	Disabled           int64  `json:"disabled"` // 因 spool 关闭（ARTEX_DB_SPOOL=0）而未接管、由调用方按旧行为处理的次数
	ReplayErrs         int64  `json:"replay_errs"`
	Quarantine         int64  `json:"quarantined"`
	NoLimit            bool   `json:"no_limit"`
	LastError          string `json:"last_error,omitempty"`
}

// spoolQueue is the append side of the spool. Every operation is non-blocking:
// a deferral must never stall a caller that is already in a failure path.
type spoolQueue struct {
	dir      string
	on       bool
	maxBytes int64
	noLimit  bool

	mu   sync.Mutex
	mem  []SpoolEntry
	wake chan struct{}

	// seq 给新片段编号，由 segMu 保护（appendToDisk 与 sealActiveLocked 是唯一
	// 写者，两者都持 segMu）。放到 mu 下会与 segMu→mu 的锁序冲突。
	seq int64

	// F282: 当前正在追加的片段与其已写字节数（滚动依据）。每条数据一个文件会让
	// 文件数 == 条数，见 appendToDisk 的注释。
	//
	// F289: active 是**追加侧独占**的片段，重放侧只在退役（seal）之后才碰它。
	// 受 segMu 保护（不是 mu）：追加持 segMu 写一行，重放持 segMu 决定自己能不能
	// 碰某个片段 —— 这把「换 inode」与「O_APPEND 到旧 inode」变成互斥，见
	// sealActiveLocked 的注释。
	active      string
	activeBytes int64

	// F364: active 片段由**哪一种**条目类型独占。片段的淘汰粒度是整片删除，
	// 所以「一个片段只装一类条目」是按类型分级淘汰的前提：混装片段一旦被删，
	// 里面的快照就被连坐，分级也就无从谈起。换类即滚动新片段（同类继续追加，
	// 滚动阈值不变，F282 的「绝不在每条数据上换片段」仍然成立）。
	//
	// 受 segMu 保护，与 active/activeBytes 同一字段组。空字符串 = 未知类型
	// （旧版本留下的片段，或活跃片段刚被淘汰成空），此时不做同类型判断。
	activeTyp string

	// segMu 串行化「片段的身份变化」（追加进活跃片段 / 封存 / 重放侧拿走一个片段）。
	// 它保护 active / activeBytes / activeTyp / seq / replaying / evicting 这一组字段，
	// 并和「重放退役 active」「容量淘汰」互斥。
	// 锁序：evictMu → segMu → mu，反向绝不允许，所以不存在环。
	segMu     sync.Mutex
	replaying string // F402 (B-34): segment currently owned by replaySpoolFile
	evicting  string // F402 (B-34): segment currently being unlinked by recapAndEnforce
	evictMu   sync.Mutex

	// replayLocked 是「一轮重放正在进行」的标记，由 sync.Mutex 实现单飞（F289
	// 缺陷④）。用它实现 TryLock 而不是 sync.Once：Once 只能挡一次，而每 15s 一轮
	// 的 WatchSpool 与恢复沿的 ReplaySpoolNow 需要**每一轮**互斥。
	replayLocked sync.Mutex

	// knownBytes 是本队列认为「已在盘上」的字节数，只用来决定**什么时候去查**真正的
	// 目录体量（enforceCapIfNeeded），从不决定删谁。
	knownBytes atomic.Int64

	// segmentBytesForTest 让测试把滚动阈值压到很小，以便在几条数据内就造出多个
	// 片段（生产路径恒为 0，取 spoolSegmentBytes）。与其它 ForTest 钩子同一惯例：
	// 只由本包测试设置，不参与生产判定。
	segmentBytesForTest int64

	// F364: 历史片段的类标记缓存（path → 是否含快照）。只由 segmentIsCheckpoint
	// 读写；有界是因为它只缓存「本进程见过且仍在盘上」的片段，而片段数
	// ≈ 总量 / spoolSegmentBytes，且淘汰时会连带失效。
	classMu  sync.Mutex
	segClass map[string]bool

	// openForTest 让测试注入一次「打不开某个片段」的情形（权限/EMFILE/IO 错误）。
	// 生产路径恒为 nil，此时用 os.Open。存在这个钩子的原因：Windows 上无法用纯 Go
	// 稳定造出「文件存在但读权限被拒」，而缺陷②的分支必须有确定性的红/绿，不能
	// 靠平台碰巧。
	openForTest func(string) (*os.File, error)

	deferred   atomic.Int64
	replayed   atomic.Int64
	dropped    atomic.Int64
	disabled   atomic.Int64
	replayErrs atomic.Int64
	quarantine atomic.Int64

	// F364: 被容量淘汰掉的**快照条目数**，单独计数。Dropped 是总丢弃数，把它
	// 和「有多少是唯一副本」混在一个数字里，正是 R349 之后一直在修的那种不可观测。
	// 运维要能一眼看出「丢的里面有没有快照」，否则「快照被淘汰」就只剩一行日志。
	droppedCheckpoints atomic.Int64

	errMu   sync.Mutex
	lastErr string
}

// SpoolEnabled reports whether deferral is on. ARTEX_DB_SPOOL=0 restores the old
// "retry then give up" behaviour — the documented escape hatch.
func SpoolEnabled() bool {
	v := strings.TrimSpace(os.Getenv("ARTEX_DB_SPOOL"))
	if v == "" {
		return true // 默认开启：R339 的 28 条正是在默认配置下丢的
	}
	switch strings.ToLower(v) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// spoolMaxBytesFromEnv lets an operator change the cap without a rebuild.
// ARTEX_DB_SPOOL_MAX_MB=0 explicitly removes the cap (troubleshooting only).
func spoolMaxBytesFromEnv() (int64, bool) {
	v := strings.TrimSpace(os.Getenv("ARTEX_DB_SPOOL_MAX_MB"))
	if v == "" {
		return spoolDefaultMaxBytes, false
	}
	var mb int64
	if _, err := fmt.Sscanf(v, "%d", &mb); err != nil || mb < 0 {
		log.Printf("[spool] ARTEX_DB_SPOOL_MAX_MB=%q 无效，按默认 %d MB", v, spoolDefaultMaxBytes>>20)
		return spoolDefaultMaxBytes, false
	}
	if mb == 0 {
		return 0, true
	}
	return mb << 20, false
}

// SetSpoolDataDir attaches the spool to this handle. The data directory is known
// only at manager construction (db.Open runs earlier), which is why this is a
// separate call rather than an Open parameter. Idempotent — a second call (tests
// reopening a handle) is a no-op.
func (d *DB) SetSpoolDataDir(dataDir string) {
	if d == nil {
		return
	}
	d.spoolOnce.Do(func() {
		q := &spoolQueue{on: SpoolEnabled(), wake: make(chan struct{}, 1)}
		q.maxBytes, q.noLimit = spoolMaxBytesFromEnv()
		d.spool = q
		if dataDir == "" {
			// 没有 data 目录（部分单测）→ 纯内存队列，重启即丢，但不影响其它逻辑。
			d.spool.setLastErr("未配置 data 目录：spool 仅内存，进程重启会丢")
			return
		}
		q.dir = filepath.Join(dataDir, spoolSubdir)
		if !q.on {
			log.Printf("[spool] ARTEX_DB_SPOOL=0 —— 恢复旧行为：PG 写回失败仍按原逻辑丢弃（R339 的 28 条会在同样条件下再丢一次）")
			return
		}
		if err := os.MkdirAll(q.dir, 0o755); err != nil {
			q.on = false
			q.setLastErr(fmt.Sprintf("创建 spool 目录 %s 失败（退回纯内存队列）: %v", q.dir, err))
			log.Printf("[spool] %s", q.lastError())
			return
		}
		log.Printf("[spool] 本地溢出队列就绪: %s（容量上限 %s，PG 写回失败的数据转存于此并自动重放）",
			q.dir, humanBytes(q.maxBytes))
	})
}

// SpoolEnabledNow reports whether this handle actually defers to disk/memory.
func (d *DB) SpoolEnabledNow() bool { return d != nil && d.spool != nil && d.spool.on }

// SpoolStats reports the current spool state.
func (d *DB) SpoolStats() SpoolStats {
	if d == nil || d.spool == nil {
		return SpoolStats{Enabled: false}
	}
	q := d.spool
	q.mu.Lock()
	mem := len(q.mem)
	q.mu.Unlock()
	files, total := q.diskFiles()
	q.knownBytes.Store(total) // 以真实体量为准，避免计数器漂移后每次 append 都扫目录
	return SpoolStats{
		Dir: q.dir, Enabled: q.on, MemOnlyPending: mem,
		DiskFiles: len(files), DiskBytes: total,
		PendingEntries: q.pendingEntries(files),
		Deferred:       q.deferred.Load(), Replayed: q.replayed.Load(),
		Dropped: q.dropped.Load(), Disabled: q.disabled.Load(),
		DroppedCheckpoints: q.droppedCheckpoints.Load(),
		CheckpointCapBytes: q.checkpointCapBytes(),
		ReplayErrs:         q.replayErrs.Load(), Quarantine: q.quarantine.Load(),
		NoLimit: q.noLimit, LastError: q.lastError(),
	}
}

// pendingEntries counts the not-yet-replayed rows still on disk. Cheap enough to
// call from a health endpoint only when there are files to look at: it streams
// each segment and counts newlines, without unmarshalling anything.
//
// 只数行不解析：这里要的是「还有多少条压在盘上」这个运维数字，解析失败的行
// （崩溃截断）仍占一行，也会在重放时被跳过，所以按行计已经够准。
func (q *spoolQueue) pendingEntries(files []string) int64 {
	var n int64
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), spoolMaxEntryBytes+4096)
		for sc.Scan() {
			if len(strings.TrimSpace(sc.Text())) > 0 {
				n++
			}
		}
		_ = f.Close()
	}
	return n
}

func (q *spoolQueue) setLastErr(msg string) {
	q.errMu.Lock()
	q.lastErr = msg
	q.errMu.Unlock()
}

func (q *spoolQueue) lastError() string {
	q.errMu.Lock()
	defer q.errMu.Unlock()
	return q.lastErr
}

// DeferSpool is the exported handoff for callers outside this package
// (server/llmpool.go's breaker state, which lives in server because the registry
// does). It mints its own idempotency key; types living outside this package rely
// on their writer's own idempotency (exactly like SaveLLMHealth's upsert +
// last_at guard), so no caller-supplied key is needed.
//
// Returns true when the payload was taken over and the caller must NOT report it
// as lost.
func (d *DB) DeferSpool(typ string, payload any) bool {
	key := spoolKey(typ)
	handled, _ := d.deferWrite(typ, key, payload)
	return handled
}

// SpoolTypeLLMHealth / SpoolTypeLLMHealthClear are the entry types the server may
// defer through DeferSpool.
const (
	SpoolTypeLLMHealth      = spoolTypLLMHealth
	SpoolTypeLLMHealthClear = spoolTypLLMHealthClear
)

// spoolKey mints an idempotency key that is stable for the lifetime of one
// deferred entry (it is serialized into the entry, so every replay attempt —
// including across process restarts — carries the same key).
func spoolKey(typ string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 熵源不可用时退化为时间戳；key 只需在同一条目内稳定，不用于安全。
		return fmt.Sprintf("%s:%d", typ, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s:%d:%s", typ, time.Now().UnixNano(), hex.EncodeToString(b[:]))
}

// deferWrite is the single entry point used by the write paths in this package.
// It never fails the caller: on any problem the entry is counted and logged, and
// the caller's own error handling still decides what surfaces.
//
// Returns (handled, err). handled=true means "the row has been taken over by the
// spool", so the caller must NOT report/drop it; handled=false means the caller
// should keep its previous behaviour (log/count/return the error).
func (d *DB) deferWrite(typ, key string, payload any) (handled bool, err error) {
	if d == nil || d.spool == nil || !d.spool.on {
		if d != nil && d.spool != nil {
			d.spool.disabled.Add(1)
		}
		return false, nil
	}
	q := d.spool
	raw, mErr := json.Marshal(payload)
	if mErr != nil {
		q.dropped.Add(1)
		q.setLastErr(fmt.Sprintf("序列化待重放数据失败（%s 丢 1 条）: %v", typ, mErr))
		return false, nil
	}
	if len(raw) > spoolMaxEntryBytes {
		q.dropped.Add(1)
		q.setLastErr(fmt.Sprintf("单条待重放数据过大 %d > %d 字节（%s 丢 1 条）", len(raw), spoolMaxEntryBytes, typ))
		return false, nil
	}
	if key == "" {
		key = spoolKey(typ)
	}
	e := SpoolEntry{Typ: typ, Key: key, Payload: raw, At: time.Now().UTC()}

	// 磁盘优先，没有「内存队列优先」这一层。
	//
	// 这个决定来自测试暴露的真实缺陷：最初的版本把条目先放进内存队列、满了才落盘，
	// 于是「进程重启」（场景③）就直接丢掉已在队列里的数据 —— 而那正是最需要保住
	// 积压的时刻（停机期间重启 art ex 是常见的运维动作）。内存队列只能当缓存，
	// 不能当「还没丢」的凭据。
	//
	// 没有 data 目录时（部分单测）退回内存，并在 SpoolStats 里明说这份积压重启会丢。
	if q.dir == "" {
		q.mu.Lock()
		if len(q.mem) >= spoolMemOnlyMax {
			q.mu.Unlock()
			q.dropped.Add(1)
			q.setLastErr(fmt.Sprintf("没有 data 目录且内存队列已满 %d 条（%s 丢 1 条；设 data 目录即可落盘）", spoolMemOnlyMax, typ))
			return false, nil
		}
		q.mem = append(q.mem, e)
		q.mu.Unlock()
		q.wakeReplay()
		return true, nil
	}
	if !q.appendToDisk(e) {
		return false, nil
	}
	q.wakeReplay()
	return true, nil
}

func (q *spoolQueue) wakeReplay() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// appendToDisk writes one entry as a JSONL line into the ACTIVE segment, rolling
// to a new segment when that one reaches spoolSegmentBytes, then enforces the
// capacity limit.
//
// F282 replaced the previous "one file per entry" shape. That version created a
// fresh spool-<nanos>-<seq>.jsonl for EVERY row and then ran enforceCap() →
// diskFiles() → a full ReadDir + per-file Stat + sort on every single append. The
// cost of appending therefore grew with the backlog: measured 1500 rows →
// 1500 files in 3.19s (≈2.1ms/row), which is superlinear in the number of pending
// rows. During a 52-minute outage the backlog is thousands of rows across three
// tables, so the component that is supposed to be *protecting* data during an
// outage was itself doing quadratic work in the failing process — and it turned
// the spool directory into a directory with tens of thousands of entries.
//
// Now: appends land in one active segment (O_APPEND, one open/write/fsync/close per
// row, which is what durability costs) and the cap is checked against a running
// byte counter instead of a fresh directory walk. A directory walk happens only
// when the counter says the cap is actually exceeded. Segment count is therefore
// (bytes / spoolSegmentBytes) instead of row count.
func (q *spoolQueue) appendToDisk(e SpoolEntry) bool {
	line, err := json.Marshal(e)
	if err != nil {
		q.dropped.Add(1)
		q.setLastErr(fmt.Sprintf("序列化失败: %v", err))
		return false
	}
	rec := append(line, '\n')

	// 滚动：当前片段已满或还没有片段 → 开一个新的。
	// 名字用「创建时刻 + 序号」，保证同名片段不会被两个进程（或多轮重启）同时写。
	segLimit := q.segmentBytesForTest
	if segLimit <= 0 {
		segLimit = spoolSegmentBytes
	}
	// F289 缺陷①：整条「选片段 → O_APPEND → 记账」都在 segMu 内。重放侧拿同一把锁
	// 才能把「此刻 active 里那几行」读干净并换 inode，两者因此互斥。
	//
	// 锁序约定（防死锁）：**持 segMu 时可以去拿 mu，反向绝不允许**。
	// 所以 active / activeBytes **只**由 segMu 保护（appendToDisk 全函数、
	// replayCandidates、sealActiveLocked 中的这一段），而 mem / seq 仍只由 mu
	// 保护 —— 两个字段组没有交叉读，也就没有环。
	q.segMu.Lock()
	// 滚动只看大小（F282 的形态必须保住：绝不能在每条数据上换片段）。
	// "让活跃片段可被重放"是重放侧的责任，走 replayCandidates → sealActiveLocked，
	// 而不是追加侧的副作用 —— 否则每条数据一个新片段，正是 F282 修掉的 O(n²)。
	//
	// F364: 换**类**也必须滚动。原因是淘汰粒度是整片段：一个片段里同时装着
	// 641KB 的快照和 502B 的 activity 时，删这个片段必然连坐快照，分级淘汰就
	// 无效了（生产实测 114 个片段里 18 个是这种混装）。代价是类型交替写入时
	// 片段数变多，但实践中 activity/tool_usage/llm_usage 连续成片、快照偶发插队，
	// 交替频率极低；且 F282 关心的「同一类连续写入只在满 8MB 时滚动」不变。
	if q.active == "" || q.activeBytes >= segLimit || q.activeTyp != e.Typ {
		q.seq++
		q.active = filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), q.seq, e.Typ))
		q.activeBytes = 0
		q.activeTyp = e.Typ
	}
	path := q.active

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		if q.active == path {
			q.active, q.activeTyp = "", "" // 下一轮重新选片段，不要把失败路径钉死在坏文件上
		}
		q.segMu.Unlock()
		q.dropped.Add(1)
		q.setLastErr(fmt.Sprintf("打开 spool 文件失败（%s 丢 1 条）: %v", e.Typ, err))
		return false
	}
	n, werr := f.Write(rec)
	if werr == nil {
		if syncErr := f.Sync(); syncErr != nil {
			// fsync 失败不判丢弃：数据大概率已在内核页缓存，重放仍能读到；
			// 但必须记下来（只有掉电才会真的丢）。
			q.setLastErr(fmt.Sprintf("spool fsync 失败（数据可能未落盘）: %v", syncErr))
		}
	}
	if closeErr := f.Close(); closeErr != nil {
		q.setLastErr(fmt.Sprintf("关闭 spool 文件失败: %v", closeErr))
	}
	if werr != nil {
		if q.active == path {
			q.active, q.activeTyp = "", ""
		}
		q.segMu.Unlock()
		q.dropped.Add(1)
		q.setLastErr(fmt.Sprintf("写 spool 文件失败（%s 丢 1 条）: %v", e.Typ, werr))
		return false
	}

	// 记账（仍持 segMu）：增量字节数，取代每次全目录扫描。
	if q.active == path {
		q.activeBytes += int64(n)
	}
	q.segMu.Unlock()

	q.addBytes(int64(n))
	q.deferred.Add(1)
	q.enforceCapIfNeeded()
	return true
}

// addBytes keeps the running total of bytes this queue believes are on disk.
func (q *spoolQueue) addBytes(n int64) { q.knownBytes.Add(n) }

// enforceCapIfNeeded runs the (directory-walking) cap enforcement only when the
// running byte counter says the cap can plausibly be exceeded. enforceCap itself
// re-reads the real sizes and drops the oldest segments until the total fits, so
// the counter never decides what gets deleted — it only decides when to look.
func (q *spoolQueue) enforceCapIfNeeded() {
	if q.noLimit || q.maxBytes <= 0 || q.dir == "" {
		return
	}
	if q.knownBytes.Load() <= q.maxBytes {
		return
	}
	q.enforceCap()
}

// enforceCap 把目录压回 maxBytes 以内，并按**价值分级**选择要淘汰的片段。
//
// F364 的分级（这是本函数与旧实现唯一的行为差异，正常路径完全不变）：
//
//	① 先按**类型各自的自有配额**淘汰。快照配额 = maxBytes * 40%（见
//	   spoolCheckpointShareNum/Den）。快照超出自己那份时，只淘汰**快照自己的**
//	   最旧片段；普通条目超出自己那份（= 总量的其余部分）时，只淘汰普通片段。
//	   ⇒ 无论 activity 涨到多少，都不可能把快照挤掉，反之亦然。
//	② 两侧都在各自配额内、但总量仍超上限（碎片化：两侧各留一点余量，加起来
//	   越界）时，从**普通条目**开始淘汰，快照最后动 —— 因为快照是唯一副本。
//	③ 只剩快照、且快照已到自有配额，总量仍超限（例如上限被运行中调小）时，
//	   淘汰最旧快照。这是有界性对「永不淘汰快照」的兜底，绝不无限增长。
//
// 每一次淘汰都**大声告警**：普通条目被淘汰沿用 F282 的「丢弃最旧片段…（该片段
// N 条）」措辞；**快照被淘汰额外点名**——用词是「⚠ 快照」，并明确写出「唯一副本，
// 不可恢复」，因为这是运维最需要立刻知道、最不该被静默的那一种丢弃。
//
// 删除之后把 knownBytes 校正回真实体量：计数器是「什么时候去查」的启发式，一旦
// 真的查过，就以查到的真实值为准，否则一个偏高的计数器会让每次 append 都去扫目录。
func (q *spoolQueue) enforceCap() {
	if q.noLimit || q.maxBytes <= 0 || q.dir == "" {
		return
	}
	q.recapAndEnforce()
}

// isCheckpointTyp 判定一个条目类型是否属于「唯一副本」层。分级淘汰只认这一个
// 判断：快照不能从别的 PG 表重建，其余每一类都能。
func isCheckpointTyp(typ string) bool { return typ == spoolTypSideCheckpoint }

// checkpointCapBytes 是快照的自有配额。取比例而非固定值，理由见常量注释。
// 单独拆出来是为了让测试能直接断言「配额是多少」，而不是靠推算。
func (q *spoolQueue) checkpointCapBytes() int64 {
	if q.maxBytes <= 0 || q.noLimit {
		return 0
	}
	capBytes := q.maxBytes * spoolCheckpointShareNum / spoolCheckpointShareDen
	if capBytes <= 0 {
		capBytes = q.maxBytes // 上限极小时不把快照配額压成 0（否则快照永不可写）
	}
	return capBytes
}

// recapAndEnforce 是 enforceCap 的实现体，拆开只是为了让上面的注释紧跟签名。
func (q *spoolQueue) recapAndEnforce() {
	q.evictMu.Lock()
	defer q.evictMu.Unlock()

	files, total := q.diskFiles()
	q.knownBytes.Store(total)
	if total <= q.maxBytes {
		return
	}
	judgeCap := q.decideEviction(files, q.maxBytes, q.checkpointCapBytes())
	if judgeCap.nothing() {
		return
	}
	var freed int64
	droppedCheckpoints := int64(0)
	for _, v := range judgeCap.victims {
		// F402 (B-34): Coordinate with appendToDisk and replaySpoolFile under segMu
		// BEFORE touching v.path on disk:
		//  - Skip any segment currently owned by replaySpoolFile (avoiding resurrection
		//    via writeSpoolFile rename or double-accounting).
		//  - Clear q.active BEFORE os.Remove so no concurrent appendToDisk can write
		//    to an unlinked inode (Unix) or trigger a sharing violation (Windows).
		q.segMu.Lock()
		if q.replaying == v.path {
			q.segMu.Unlock()
			continue
		}
		q.evicting = v.path
		if q.active == v.path {
			q.active, q.activeBytes, q.activeTyp = "", 0, ""
		}
		q.segMu.Unlock()

		func() {
			defer func() {
				q.segMu.Lock()
				if q.evicting == v.path {
					q.evicting = ""
				}
				q.segMu.Unlock()
			}()
			fi, statErr := os.Stat(v.path)
			if statErr != nil {
				return
			}
			// F282: 按**条目**计丢弃，先数行再删。滚动片段后一个片段含多条，按片段
			// 计会把「丢了 5000 条」报成「丢了 1 条」，而这正是 R339 之后最不能接受的
			// 那种不诚实的账。
			lost := q.pendingEntries([]string{v.path})
			if rmErr := os.Remove(v.path); rmErr != nil {
				if !os.IsNotExist(rmErr) {
					q.setLastErr(fmt.Sprintf("spool 超限但删除最旧片段失败: %v", rmErr))
				}
				return
			}
			total -= fi.Size()
			freed += fi.Size()
			q.dropped.Add(lost)
			if v.label == "checkpoint" {
				q.droppedCheckpoints.Add(lost)
				droppedCheckpoints += lost
				// 最高价值的数据被丢：措辞必须点名快照，且说明不可恢复。
				q.setLastErr(fmt.Sprintf(
					"⚠ spool 快照（side_checkpoint，会话历史唯一副本，不可恢复）超出自有配额 %s，"+
						"已丢弃最旧快照片段 %s（该片段 %d 条快照，累计丢弃 %d 条）—— 提高 ARTEX_DB_SPOOL_MAX_MB 可避免",
					humanBytes(q.checkpointCapBytes()), filepath.Base(v.path), lost, q.dropped.Load()))
			} else {
				q.setLastErr(fmt.Sprintf("spool 超过容量上限 %s，已丢弃最旧片段 %s（该片段 %d 条，累计丢弃 %d 条）",
					humanBytes(q.maxBytes), filepath.Base(v.path), lost, q.dropped.Load()))
			}
			log.Printf("[spool] %s", q.lastError())
		}()
	}
	if droppedCheckpoints > 0 {
		log.Printf("[spool] ⚠⚠ 本轮共丢弃 %d 条快照（本次释放 %s）—— 快照是会话历史的唯一副本",
			droppedCheckpoints, humanBytes(freed))
	}
	q.knownBytes.Store(total)
}

// spoolVictim 是「要被删掉的片段」及其所属层，仅用于挑选告警措辞。
type spoolVictim struct {
	path  string
	label string // "checkpoint" | "ordinary"
	size  int64
}

// evictionPlan 是一次淘汰的确定性结果。抽成纯函数（不碰文件系统、不改队列状态）
// 的目的是让「淘汰谁」可以被直接断言，而不是只能从副作用反推。
type evictionPlan struct {
	victims []spoolVictim
	// total 是淘汰前总字节，ckpt 是其中属于快照的字节（都是片段体量口径）。
	total, ckpt int64
	// capBytes / ckptCap 是决策时用的两个配额。
	capBytes, ckptCap int64
}

func (p evictionPlan) nothing() bool { return len(p.victims) == 0 }

// spoolSeg 是一个片段在淘汰决策里的视图。ckpt 表示「整段都是快照」；片段是否
// 混装不影响这里 —— 本版本保证不混装（见 activeTyp），而历史遗留的混装片段
// 按普通类处理，于是它只会先于快照被淘汰，不会让快照背锅。
type spoolSeg struct {
	path string
	size int64
	ckpt bool
}

// decideEviction 是分级的**全部**逻辑。除 os.Stat 外不碰文件系统、不改队列状态，
// 于是「淘汰谁」可以被直接断言，而不必从副作用反推。
//
// 顺序（与 enforceCap 的注释一一对应）：
//
//	① 快照超出自有配额：从最旧的快照开始删，直到快照回到配额内。
//	② 普通条目超出「总上限 − 快照自有配额」：从最旧的普通条目开始删。
//	③ 两侧都在配额内但总量仍超：先删普通条目（快照最后动），直到总量回到上限。
//	④ 普通条目已删光、总量仍超（只剩快照 / 上限被调小）：删最旧快照，保证有界。
func (q *spoolQueue) decideEviction(files []string, maxBytes, ckptCap int64) evictionPlan {
	plan := evictionPlan{capBytes: maxBytes, ckptCap: ckptCap}
	segs := make([]spoolSeg, 0, len(files))
	for _, path := range files { // diskFiles 返回 oldest-first
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}
		s := spoolSeg{path: path, size: fi.Size(), ckpt: q.segmentIsCheckpoint(path)}
		segs = append(segs, s)
		plan.total += s.size
		if s.ckpt {
			plan.ckpt += s.size
		}
	}
	if plan.total <= maxBytes {
		return plan
	}

	marked := map[string]bool{}
	take := func(s spoolSeg) {
		if marked[s.path] {
			return
		}
		marked[s.path] = true
		label := "ordinary"
		if s.ckpt {
			label = "checkpoint"
		}
		plan.victims = append(plan.victims, spoolVictim{path: s.path, label: label, size: s.size})
	}

	ckptNow, ordNow := plan.ckpt, plan.total-plan.ckpt

	// ① 快照超出自有配额 → 只删快照。
	if ckptCap > 0 && ckptNow > ckptCap {
		for _, s := range segs {
			if ckptNow <= ckptCap {
				break
			}
			if !s.ckpt {
				continue
			}
			take(s)
			ckptNow -= s.size
		}
	}

	// ② 普通条目只能占「总上限 − 当前快照占用」。用**当前**占用而不是固定预留：
	// 快照没攒满时普通条目可以用满剩下的空间（少丢可重建的数据），一旦快照真的
	// 涨上来，普通条目先被挤 —— 弹性缓冲在普通一侧，唯一副本一侧不吃压力。
	ordinaryCap := maxBytes - ckptNow
	if ordinaryCap < 0 {
		ordinaryCap = 0
	}
	for _, s := range segs {
		if ordNow <= ordinaryCap {
			break
		}
		if s.ckpt {
			continue
		}
		take(s)
		ordNow -= s.size
	}

	// ③④ 总量仍超上限：先普通、后快照（快照最后动）。
	for _, ordinaryPass := range [2]bool{true, false} {
		for _, s := range segs {
			if ckptNow+ordNow <= maxBytes {
				break
			}
			if marked[s.path] {
				continue
			}
			if s.ckpt == ordinaryPass { // ordinaryPass=true 时跳过快照
				continue
			}
			take(s)
			if s.ckpt {
				ckptNow -= s.size
			} else {
				ordNow -= s.size
			}
		}
	}
	return plan
}

// spoolSegmentName names one new segment. It is created by the append side only.
//
// F289 缺陷④：重放侧的临时文件名与这里**必须分属不同命名空间** —— 临时文件用
// ".tmp-<pid>-<seq>-<nanos>" 后缀，而片段名恒以 ".jsonl" 结尾，于是
//
//	· 重放侧自己的 ReadDir 不会把临时文件当片段看见；
//	· 一个崩溃遗留的临时文件即使被误当片段列出，也只会被读成「含无法解析的行」
//	  并保留，绝不会伪装成空片段进而在重放后被删掉。
//
// F364：名字里还带**类标记**（-ck 快照 / -od 普通）。片段是淘汰的最小单位，
// 「这一段是快照还是普通条目」必须能在不读文件的情况下答出来 —— 否则每轮
// 容量检查都要为每个片段读一行（快照行有 600KB+），而淘汰本身发生在容量边缘，
// 那正是最不该再叠加 I/O 的时刻。类标记同时让 spool 目录自解释。
// typ 是变参：生产路径恒传入条目类型（走「不读文件就知类」的快路径）；不传则
// 名字里不带类标记，读取时由 segmentIsCheckpoint 按首行探测（历史片段的同一条路）。
// 这样既让生产路径零 I/O，又让测试可以造出「无标记的遗留片段」并覆盖探测分支。
func spoolSegmentName(t time.Time, seq int64, typ ...string) string {
	class := ""
	if len(typ) > 0 && typ[0] != "" {
		class = spoolSegMarkOrdinary
		if isCheckpointTyp(typ[0]) {
			class = spoolSegMarkCheckpoint
		}
	}
	return "spool-" + t.UTC().Format("20060102T150405.000000000Z07") +
		fmt.Sprintf("-%06d", seq%1000000) + class + ".jsonl"
}

// 片段类标记。追加在 ".jsonl" 之前。历史片段（F364 之前写的）两者都没有，
// 于是要靠首行探测 —— 见 segmentIsCheckpoint。
const (
	spoolSegMarkCheckpoint = "-ck"
	spoolSegMarkOrdinary   = "-od"
)

// segmentIsCheckpoint reports whether one segment holds side_checkpoints, i.e.
// whether deleting it destroys unique data. It never guesses "ordinary" for a
// segment it cannot read: unreadable ⇒ treated as checkpoint, because treating a
// broken ordinary segment as a checkpoint only delays its eviction, while the
// reverse silently destroys session history.
func (q *spoolQueue) segmentIsCheckpoint(path string) bool {
	base := filepath.Base(path)
	switch {
	case strings.HasSuffix(base, spoolSegMarkCheckpoint+".jsonl"):
		return true
	case strings.HasSuffix(base, spoolSegMarkOrdinary+".jsonl"):
		return false
	}
	// 历史片段（F364 之前）：没有类标记，只能看首行。只在容量边缘、且只对
	// 遗留片段发生；结果缓存，避免同一片段被反复探测。
	q.classMu.Lock()
	if v, ok := q.segClass[path]; ok {
		q.classMu.Unlock()
		return v
	}
	q.classMu.Unlock()

	ckpt := true // 读不出来就按快照对待（见函数注释）
	f, err := os.Open(path)
	if err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), spoolMaxEntryBytes+4096)
		if sc.Scan() {
			var e SpoolEntry
			if uErr := json.Unmarshal([]byte(strings.TrimSpace(sc.Text())), &e); uErr == nil {
				ckpt = isCheckpointTyp(e.Typ)
			}
		}
		_ = f.Close()
	}
	q.classMu.Lock()
	if q.segClass == nil {
		q.segClass = map[string]bool{}
	}
	q.segClass[path] = ckpt
	q.classMu.Unlock()
	return ckpt
}

// segmentRefs lists the on-disk segments that hold data, oldest-first, together
// with their total size. It does NOT filter out the active segment: it is used for
// the disk/cap accounting (which must count every byte that is really on disk).
// The *replay* order is a different question and is answered by replayCandidates.
func (q *spoolQueue) segmentRefs() ([]string, int64) {
	if q.dir == "" {
		return nil, 0
	}
	ents, err := os.ReadDir(q.dir)
	if err != nil {
		return nil, 0
	}
	type seg struct {
		path string
		mod  time.Time
		size int64
	}
	var segFiles []seg
	var total int64
	for _, ent := range ents {
		if ent.IsDir() || !strings.HasPrefix(ent.Name(), "spool-") || !strings.HasSuffix(ent.Name(), ".jsonl") {
			continue
		}
		info, iErr := ent.Info()
		if iErr != nil {
			continue
		}
		segFiles = append(segFiles, seg{path: filepath.Join(q.dir, ent.Name()), mod: info.ModTime(), size: info.Size()})
		total += info.Size()
	}
	sort.Slice(segFiles, func(i, j int) bool {
		if segFiles[i].mod.Equal(segFiles[j].mod) {
			return segFiles[i].path < segFiles[j].path
		}
		return segFiles[i].mod.Before(segFiles[j].mod)
	})
	out := make([]string, len(segFiles))
	for i, s := range segFiles {
		out[i] = s.path
	}
	return out, total
}

// diskFiles lists spool segments oldest-first: the **accounting** view, which
// includes the active segment (its bytes really are on disk, and the capacity cap
// must count them). SpoolStats/pendingEntries/enforceCap use this.
//
// F289 缺陷①：**重放**绝不能直接用它。旧实现把「列出所有片段」和「重放顺序」
// 当成同一件事，于是活跃片段（append 侧的独占地盘）也被重放：
//
//	① appendToDisk 拿到 q.active 路径，释放锁，然后 O_APPEND 写
//	② replaySpoolFile 把同一个 path 当"已完成片段"读完
//	③ 读完 tmp+rename 覆盖该 path ⇒ 换 inode
//	④ appendToDisk 的 O_APPEND 写的还是旧 inode
//	⑤ ⇒ 新写入的数据在旧 inode 上，rename 后消失；而 deferred 已经 +1
//
// 重放侧现在走 replayCandidates（把活跃片段退役之后才重放），见那里的注释。
// 这里刻意**保持**"含活跃片段"的语义：它是统计口径，改了会让 Cap/Stats 少算
// 正在写入的字节（F275/F282 的容量用例正是靠它记账）。
func (q *spoolQueue) diskFiles() ([]string, int64) {
	return q.segmentRefs()
}

// replayCandidates returns the segments a replay round may touch, oldest-first.
//
// F289 缺陷①：排除活跃片段，但**不能**靠"永不重放活跃片段"来排除 —— 那会让
// 最后一次追加永久卡住。正确做法是让活跃片段先退役（sealActiveLocked），
// 于是它变成一个普通片段可被安全重放，而新的 active 仍然被排除。
//
// 安全性来自 segMu：appendToDisk 的「选片段 → O_APPEND → 记账」全在 segMu 内，
// 所以重放侧退役 active 时，不可能有一次 append 正写到旧 inode 上；退役之后
// 的 append 只会打开新路径。rename 因此不可能吞掉任何一次 append。
func (q *spoolQueue) replayCandidates() []string {
	q.segMu.Lock()
	defer q.segMu.Unlock()

	// 先把活跃片段退役：它里面已经写进去的那几行也必须可重放，否则"PG 恢复后
	// 追加停止、活跃片段永远不再滚动"就是永久卡住（尾部饥饿）。退役只在它有
	// 字节时做 —— 空片段退役只会白白造名字。
	// 退役后 q.active 指向一个**新的**片段，它在下面同样被排除：重放绝不能把
	// 正在被追加的文件当"已排空"删掉，那比换 inode 更直接地删数据。
	if q.active != "" && q.activeBytes > 0 {
		q.sealActiveLocked()
	}
	files, _ := q.segmentRefs()
	if q.active == "" {
		return files
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		if f != q.active {
			out = append(out, f)
		}
	}
	return out
}

// sealActiveLocked retires the current active segment so that the replay side may
// rewrite it. Caller must hold segMu.
//
// 它只做一件事：把 active 指到下一个新片段。"旧片段已不是追加目标"这件事就是
// 封存，重放侧从此以后 rename 它不会吞掉任何 append。
//
// 调用者要负责"先唤醒一轮重放"：封存让旧片段进入重放候选，而追加侧唯一会自己
// 唤醒重放的时机是 deferWrite 之后 —— 一条正在被反复重试回写的条目会一直
// appendToDisk，所以 appendToDisk 在封存时显式 wakeReplay（见那里）。
// F364: 封存后的新片段**不预设类型**（activeTyp = ""），下一次追加按自己的类型
// 重新选类。这样封存不会把类型锁死，也不会让「刚封存的那个片段」被误判成新类型。
func (q *spoolQueue) sealActiveLocked() {
	if q.active == "" {
		return
	}
	q.seq++
	q.active = filepath.Join(q.dir, spoolSegmentName(time.Now().UTC(), q.seq, ""))
	q.activeBytes = 0
	q.activeTyp = ""
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "0"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, units[i])
}

// ReplaySpoolNow runs one replay round synchronously. server's dbGate calls it on
// the recovery edge so the backlog is written BEFORE the planner/worker wake-up
// reads anything back (F275: "恢复即重放", not "恢复后 15 秒内重放").
func (d *DB) ReplaySpoolNow(ctx context.Context) {
	if d == nil || d.spool == nil {
		return
	}
	d.replaySpoolOnce(ctx)
}

// WatchSpool runs the background replay loop until ctx is cancelled. A PG outage
// is not an error here: every failed round simply retries on the next tick, which
// is precisely the "PG 恢复后自动重放" requirement.
func (d *DB) WatchSpool(ctx context.Context) {
	if d == nil || d.spool == nil || d.spool.dir == "" {
		return
	}
	q := d.spool
	t := time.NewTicker(spoolReplayInterval)
	defer t.Stop()
	// 启动即跑一轮：进程重启后 spool 里可能已有积压（场景③）。
	d.replaySpoolOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.replaySpoolOnce(ctx)
		case <-q.wake:
			d.replaySpoolOnce(ctx)
		}
	}
}

// replaySpoolOnce runs ONE replay round: the in-memory queue first, then the disk
// segments, stopping at the first availability-class failure (PG is still down —
// no point burning through the whole backlog).
//
// F289 缺陷④：**单飞**。ReplaySpoolNow（server/dbgate.go 的恢复沿，跑在探测
// goroutine 里）与 WatchSpool（每 15s 一轮的 tick + wake）会并发进入这里。
// 两轮同时重放同一片段时，旧实现两边都用固定的 path+".tmp"：
//
//	A 读到 100 行 → B 读到 100 行 → 两边各自 O_TRUNC 写同一个 tmp →
//	交叉写出的 tmp 是两批 remainder 的半行混杂 JSONL → 各自 rename →
//	先 rename 的赢，另一个把赢家的内容覆盖掉。
//
// 混杂行之后会被当成「崩溃截断」跳过，也就是**静默丢数据**。用 sync.Mutex 的
// TryLock 做单飞：重放是幂等的，"这一轮被谁做了"无差别，但绝不能同时做两遍。
// 用 TryLock 而不是 Lock：恢复沿的调用方在探测 goroutine 里同步等，绝不希望它
// 排队等一轮 200 条的重放（R355 已点出 onRecover 没有 deadline 的问题）。
func (d *DB) replaySpoolOnce(ctx context.Context) {
	if d == nil || d.spool == nil {
		return
	}
	q := d.spool
	if !q.replayLocked.TryLock() {
		return // 另一轮正在重放：让它做，这一轮直接放弃（幂等，无损失）
	}
	defer q.replayLocked.Unlock()

	budget := spoolReplayBatch
	for i := 0; i < spoolReplayBatch && budget > 0; i++ {
		if ctx.Err() != nil {
			return
		}
		q.mu.Lock()
		if len(q.mem) == 0 {
			q.mu.Unlock()
			break
		}
		e := q.mem[0]
		q.mem = q.mem[1:]
		q.mu.Unlock()
		if d.replaySpoolEntry(ctx, e) {
			q.replayed.Add(1)
			budget--
			continue
		}
		q.mu.Lock()
		q.mem = append([]SpoolEntry{e}, q.mem...)
		q.mu.Unlock()
		return
	}
	for _, f := range q.replayCandidates() {
		if ctx.Err() != nil {
			return
		}
		if budget <= 0 {
			q.wakeReplay()
			return
		}
		q.segMu.Lock()
		if q.evicting == f {
			q.segMu.Unlock()
			continue
		}
		q.replaying = f
		q.segMu.Unlock()

		var keepGoing, drained bool
		var processed int
		func() {
			defer func() {
				q.segMu.Lock()
				if q.replaying == f {
					q.replaying = ""
				}
				q.segMu.Unlock()
			}()
			keepGoing, drained, processed = d.replaySpoolFileBudget(ctx, f, budget)
			// drained=true 表示这个片段已经没有待重放的条目，可以删掉。
			// 绝不因为「重放失败但条目已回写」就删文件 —— 那条路径下面的 writeSpoolFile
			// 已经把剩余条目写回同一路径，删了就是丢数据。
			if drained {
				if rmErr := os.Remove(f); rmErr != nil && !os.IsNotExist(rmErr) {
					q.setLastErr(fmt.Sprintf("重放完成但删除片段失败（下一轮会再重放一遍，由幂等键兜底）: %v", rmErr))
				}
			}
		}()
		budget -= processed
		if !keepGoing {
			return // PG 仍不可用或 ctx 已取消，保留剩余片段等下一轮
		}
		if budget <= 0 && !drained {
			q.wakeReplay()
			return
		}
	}
}

// replaySpoolFile replays one JSONL segment.
//
//	keepGoing=false → PG is unavailable; stop this round (do not walk the rest).
//	drained=true    → every entry was applied (or quarantined); the file may be removed.
//
// 有条目留下时（PG 仍不可用），剩余条目被原子地写回同一路径，drained=false。
//
// F282 修掉一个 P1：keepGoing 是**具名返回值**，零值是 false，而这个函数在
// 「整片重放成功」的路径上从不把它设成 true —— 于是 replaySpoolOnce 每轮只要
// 遇到第一个片段就 return，**每轮只重放一个片段**。在旧的「一条目一文件」形态里
// 这看不出来（一个文件就一条，一轮一条还算"能动"）；改成滚动片段后这是 8MB/片段
// 的积压，PG 恢复后每 15 秒才推进一个片段，一次 52 分钟停机攒下的数十个片段要
// 几分钟到几十分钟才排完，而 dbGate 那个"恢复即重放"的同步调用只处理一个片段就
// 返回，业务层看到的仍是残缺数据。实测：60 条 / 5 片段，单轮只落库 14 条。
//
// 现在成功路径显式 keepGoing=true。
//
// F289 缺陷②：读取失败绝不能被当成「已排空」。旧实现 `os.Open` 失败一律
// `return true, true`，调用方随即 `os.Remove` —— 权限/EMFILE/IO 错误会**直接删掉
// 尚未重放的数据**（spool 存在的前提就是"数据不能丢"）。现在只有
// os.IsNotExist 才算真消失；其它错误 = drained=false，保留并记错。同理必须查
// sc.Err()：Scanner 在超长行（> spoolMaxEntryBytes）或底层 IO 错误时会**静默停
// 止**，此时"读到的条目都成功了"不代表"片段已排空"。
func (d *DB) replaySpoolFile(ctx context.Context, path string) (keepGoing, drained bool) {
	keepGoing, drained, _ = d.replaySpoolFileBudget(ctx, path, 0)
	return keepGoing, drained
}

func (d *DB) replaySpoolFileBudget(ctx context.Context, path string, limit int) (keepGoing, drained bool, processed int) {
	if ctx.Err() != nil {
		return false, false, 0
	}
	open := os.Open
	if d.spool != nil && d.spool.openForTest != nil {
		open = d.spool.openForTest
	}
	f, err := open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return true, true, 0 // 真消失（另一轮已处理/刚被删）：无需处理
		}
		d.spool.setLastErr(fmt.Sprintf("打开 spool 片段失败，保留待重放（不当作已排空）: %s: %v",
			filepath.Base(path), err))
		return true, false, 0
	}
	var entries []SpoolEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), spoolMaxEntryBytes+4096)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e SpoolEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			// 崩溃留下的半行：按截断跳过并点名，不能因一行损坏堵住整个片段。
			d.spool.setLastErr(fmt.Sprintf("spool 片段 %s 含无法解析的行（按崩溃截断跳过）: %v",
				filepath.Base(path), err))
			continue
		}
		entries = append(entries, e)
	}
	scanErr := sc.Err()
	_ = f.Close()
	if scanErr != nil {
		// 扫描没读完：**不做**任何 remainder 重写（那会把没读到的行连同原片段一起
		// 抹掉）。已读到的条目照常尝试重放，但 drained 恒为 false，文件保留。
		d.spool.setLastErr(fmt.Sprintf("读取 spool 片段未完成（超长行/IO 错误），保留片段待下一轮: %s: %v",
			filepath.Base(path), scanErr))
	}

	if scanErr != nil {
		// 读不全的片段整片留给下一轮，**一条都不尝试**：否则已读到的条目会被应用、
		// 又被 writeSpoolFile 之外的路径重复写回，同一批数据在下一轮出现两份
		// （幂等键能挡住重复行，但会让 Tries 的推进变慢）。
		return true, false, 0
	}

	keepGoing = true // 成功路径的默认值：本片能处理完就继续下一个片段
	var remainder []SpoolEntry
	for i, e := range entries {
		if ctx.Err() != nil {
			remainder = append(remainder, entries[i:]...)
			keepGoing = false
			break
		}
		if limit > 0 && processed >= limit {
			remainder = append(remainder, entries[i:]...)
			break
		}
		if !d.replaySpoolEntry(ctx, e) {
			remainder = append(remainder, entries[i:]...)
			keepGoing = false
			break
		}
		processed++
		d.spool.replayed.Add(1)
	}
	if len(remainder) == 0 {
		return keepGoing, true, processed
	}
	// If no entries were consumed from this segment, leave the original file
	// untouched instead of doing a redundant tmp+rename rewrite during shutdown/outage.
	if len(remainder) == len(entries) {
		return keepGoing, false, processed
	}
	if err := writeSpoolFile(path, remainder); err != nil {
		d.spool.setLastErr(fmt.Sprintf("重写 spool 片段失败（保留原片段）: %v", err))
		return keepGoing, false, processed
	}
	return keepGoing, false, processed
}

// spoolTmpName builds a UNIQUE temporary name for one segment rewrite.
//
// F289 缺陷④（第二道保险）：旧实现固定用 path+".tmp"，于是两个进程（或同一进程
// 里没被单飞挡住的两个 goroutine、或上一轮崩溃遗留的 tmp）会写同一个临时文件，
// 交叉写入后各自 rename —— 片段变成半行混杂的 JSONL。这里带上 pid + 单调序号 +
// 纳秒时间戳，任何两个写者都不可能撞名。
//
// 后缀刻意**不以 ".jsonl" 结尾**（见 spoolSegmentName 的注释），所以重放侧的
// 片段枚举永远不会把临时文件当片段。
func spoolTmpName(path string) string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s.tmp-%d-%d-%d", path, os.Getpid(), spoolTmpSeq.Add(1), time.Now().UnixNano())
	}
	return fmt.Sprintf("%s.tmp-%d-%d-%d-%s", path, os.Getpid(), spoolTmpSeq.Add(1),
		time.Now().UnixNano(), hex.EncodeToString(b[:]))
}

var spoolTmpSeq atomic.Uint64

// writeSpoolFile atomically replaces a segment with the entries still pending.
func writeSpoolFile(path string, entries []SpoolEntry) error {
	tmp := spoolTmpName(path)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, e := range entries {
		line, mErr := json.Marshal(e)
		if mErr != nil {
			continue
		}
		if _, wErr := w.Write(append(line, '\n')); wErr != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return wErr
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// replaySpoolEntry attempts one write. Returns false ONLY for an
// availability-class failure (PG still down). A non-availability failure is
// retried a bounded number of times and then quarantined: a permanently invalid
// row (FK violation, oversize) must not wedge the queue.
//
// F289 缺陷③核查结论（**R355 该条为误报**，实测见 db/f289_*_test.go）：这一版的
// Tries 递增随 e 的副本被 appendToDisk 写回盘上，跨轮累加确实是有效的；而
// remainder 只收集"可用性失败"的那些条目，那类条目走的是 `return false`
// **早于** `e.Tries++`，所以不存在"用未递增副本把 Tries 抹回 0"。两条路径互斥。
// 保留 return-void-copy 的形状（不放宽成返回副本）正是为了避免这种混淆。
func (d *DB) replaySpoolEntry(ctx context.Context, e SpoolEntry) bool {
	// F402 (B-33): Graceful shutdown cancels ctx while WatchSpool is replaying.
	// Never treat context cancellation as a permanent data error — leave the
	// entry untouched on disk without incrementing Tries or quarantining it.
	if ctx.Err() != nil {
		return false
	}
	err := d.applySpoolEntry(ctx, e)
	if err == nil {
		return true
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || IsUnavailable(err) {
		return false
	}
	e.Tries++
	d.spool.replayErrs.Add(1)
	if e.Tries >= spoolMaxTries {
		d.spool.quarantine.Add(1)
		d.spool.setLastErr(fmt.Sprintf("spool 条目 %s/%s 重放 %d 次仍失败，已隔离（不再阻塞队列）: %v",
			e.Typ, e.Key, e.Tries, err))
		log.Printf("[spool] %s", d.spool.lastError())
		return true
	}
	if !d.spool.appendToDisk(e) {
		d.spool.setLastErr(fmt.Sprintf("spool 条目重放失败且回写失败（丢弃）: %v", err))
	}
	return true
}

// applySpoolEntry dispatches one entry to its writer.
func (d *DB) applySpoolEntry(ctx context.Context, e SpoolEntry) error {
	switch e.Typ {
	case spoolTypActivity:
		var p spoolActivityPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return fmt.Errorf("解析 activity 载荷: %w", err)
		}
		return d.replayActivityOnce(ctx, e.Key, p.ExplorationID, p.Activity, e.At)
	case spoolTypToolUsage:
		var u ToolUsage
		if err := json.Unmarshal(e.Payload, &u); err != nil {
			return fmt.Errorf("解析 tool_usage 载荷: %w", err)
		}
		return d.replayToolUsageOnce(ctx, e.Key, &u)
	case spoolTypLLMUsage:
		var u LLMUsage
		if err := json.Unmarshal(e.Payload, &u); err != nil {
			return fmt.Errorf("解析 llm_usage 载荷: %w", err)
		}
		return d.replayLLMUsageOnce(ctx, e.Key, &u)
	case spoolTypLLMHealth:
		var h LLMHealth
		if err := json.Unmarshal(e.Payload, &h); err != nil {
			return fmt.Errorf("解析 llm_health 载荷: %w", err)
		}
		// SaveLLMHealth 自身是 upsert + `last_at <= EXCLUDED.last_at` 守卫，
		// 重放两次收敛为同一结果，无需幂等键。
		return d.saveLLMHealthContext(ctx, h)
	case spoolTypLLMHealthClear:
		var id int64
		if err := json.Unmarshal(e.Payload, &id); err != nil {
			return fmt.Errorf("解析 llm_health_clear 载荷: %w", err)
		}
		// DELETE 天然幂等。
		return d.clearLLMHealthContext(ctx, id)
	case spoolTypSideCheckpoint:
		var p spoolSideCheckpointPayload
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			return fmt.Errorf("解析 side_checkpoint 载荷: %w", err)
		}
		return d.replaySideCheckpointOnce(ctx, e.Key, p.Snapshot)
	default:
		return fmt.Errorf("%w: %q", errSpoolUnknownType, e.Typ)
	}
}

var errSpoolUnknownType = errors.New("未知的 spool 条目类型")

// =====================================================================
// 幂等保护：spool_replay_key
// =====================================================================

// spoolReplayKeySchema creates the idempotency ledger. It is created lazily on
// first replay rather than added to schema.sql, because it exists ONLY to protect
// replay — a deployment that never defers never needs it, and adding a table to
// the main schema bundle would touch every startup path for a rare case.
//
// The table is one row per *applied* deferred entry, i.e. only rows that actually
// went through an outage recovery. It therefore stays small by construction.
const spoolReplayKeySchema = `
CREATE TABLE IF NOT EXISTS spool_replay_key (
    key        TEXT PRIMARY KEY,
    typ        TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`

// spoolSchemaGuard memoises ONLY success, and it does so PER HANDLE (the fields
// live on DB, not in a package-level var). F282 fixed two defects in this spot:
//
//  1. P0 — the original used a process-level `sync.Once`, which caches its effect
//     for the life of the process, including a FAILURE. That is inverted for this
//     call site: spool exists precisely for the case where PostgreSQL was
//     unavailable, so the FIRST replay attempt necessarily happens while PG is
//     still down (WatchSpool ticks every 15s, and dbGate's recovery edge calls
//     ReplaySpoolNow as well). The Once remembered that first connection error
//     forever, so after PG came back ensureSpoolReplayKey still returned the stale
//     error, applyOnce never got a transaction, and the entire spool stayed on
//     disk — never drained. Measured: a dead handle first, then a live one; the
//     live handle still returned `创建 spool_replay_key: ... connection refused`.
//     Now success is cached (table exists → no re-DDL per entry) but a failure is
//     NOT, so the next replay round retries. A retry costs one cheap
//     `CREATE TABLE IF NOT EXISTS` only while the outage lasts, and the replay loop
//     is already rate-limited by spoolReplayInterval.
//
//  2. Per-handle rather than process-global, because `spool_replay_key` is a
//     DATABASE object: with a process-wide flag, a second handle pointed at a
//     different database would skip the DDL and then fail every claim with
//     42P01 (undefined_table), which is not availability-class — the entries would
//     be retried spoolMaxTries times and then quarantined. Keying the memo on the
//     handle makes "the table exists" a statement about the handle's own database.

// ensureSpoolReplayKey creates the guard table, memoising success only.
func (d *DB) ensureSpoolReplayKey(ctx context.Context) error {
	if d == nil {
		return errors.New("spool: nil DB handle")
	}
	d.spoolSchemaMu.Lock()
	defer d.spoolSchemaMu.Unlock()
	if d.spoolSchemaOK {
		return nil
	}
	if _, err := d.ExecContext(ctx, spoolReplayKeySchema); err != nil {
		d.spoolSchemaErr = fmt.Errorf("创建 spool_replay_key: %w", err)
		return d.spoolSchemaErr // 不缓存：PG 恢复后下一轮必须能重试成功
	}
	// 清理旧键，避免无限增长：幂等键只在「重放进行中/刚完成」有意义，
	// 30 天前的键不可能与当前 spool 条目重叠。
	if _, err := d.ExecContext(ctx, `DELETE FROM spool_replay_key WHERE applied_at < now() - interval '30 days'`); err != nil {
		log.Printf("[spool] 清理过期幂等键失败（不影响重放）: %v", err)
	}
	d.spoolSchemaOK, d.spoolSchemaErr = true, nil
	return nil
}

// applyOnce runs fn inside a transaction that first claims key in
// spool_replay_key. If the key is already there, fn is skipped and (false, nil)
// is returned: the entry was applied by an earlier attempt (crash after COMMIT,
// or an overlapping replay round).
//
// 这就是「重放不产生重复数据」的全部机制，而且对业务表零侵入。
func (d *DB) applyOnce(ctx context.Context, key, typ string, fn func(*sql.Tx) error) (applied bool, err error) {
	if err := d.ensureSpoolReplayKey(ctx); err != nil {
		return false, err
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck
	var got string
	err = tx.QueryRowContext(ctx, `INSERT INTO spool_replay_key(key, typ) VALUES ($1,$2)
		ON CONFLICT (key) DO NOTHING RETURNING key`, key, typ).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // 已应用过
	}
	if err != nil {
		return false, err
	}
	if err := fn(tx); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// replayActivityOnce replays one deferred activity row.
//
// F372: at is the ORIGINAL write moment (SpoolEntry.At), and it is now written
// into created_at instead of letting the column take DEFAULT now().
//
// The defect this fixes: a step captured 15 minutes before an outage used to be
// stamped "just now" when the spool drained, because insertActivityTx did not
// list created_at. That silently rewrote the activity timeline: idx_act_latest
// (created_at DESC), LastActivityAll's MAX(created_at) (the task's "ran until"
// time, used for run-duration) and TokenDailyAll's per-day buckets all reported
// the replay moment rather than when the step actually happened. The payload
// always carried the timestamp; it was simply never used.
//
// Why writing a PAST timestamp is safe here (verified before making this change):
//   - activity.created_at is `TIMESTAMPTZ NOT NULL DEFAULT now()`, i.e. DEFAULT is
//     a fallback, and explicitly writing the column is the intended usage;
//   - there is NO trigger on activity (schema.sql creates only *_upd updated_at
//     triggers on other tables), so nothing overwrites the value;
//   - no query derives "freshness" from created_at vs now(), so an older row
//     cannot look like a live one. The two windowed queries are TokenDailyAll
//     (`created_at >= now() - N days`, which now buckets the row on the day it
//     really happened — the correct answer, and what this fix is FOR) and
//     LastActivityAll (MAX, which can only become more accurate).
//
// a.CreatedAt is preferred when set: the caller that had one (restore paths) had
// more information than the spool timestamp. Otherwise the spool's own At is the
// authoritative capture time. Both can be zero (a test or an in-memory-only
// entry), in which case the column default applies.
func (d *DB) replayActivityOnce(ctx context.Context, key string, expID int64, a Activity, at time.Time) error {
	if expID <= 0 {
		return fmt.Errorf("activity 载荷缺少 exploration_id")
	}
	// a.CreatedAt 优先（见上）；它为零时才退回 spool 捕获时刻。
	if a.CreatedAt.IsZero() {
		a.CreatedAt = at
	}
	_, err := d.applyOnce(ctx, key, spoolTypActivity, func(tx *sql.Tx) error {
		return insertActivityTxContext(ctx, tx, expID, a, a.CreatedAt)
	})
	return err
}

func (d *DB) replayToolUsageOnce(ctx context.Context, key string, u *ToolUsage) error {
	_, err := d.applyOnce(ctx, key, spoolTypToolUsage, func(tx *sql.Tx) error {
		return insertToolUsageTxContext(ctx, tx, u)
	})
	return err
}

func (d *DB) replayLLMUsageOnce(ctx context.Context, key string, u *LLMUsage) error {
	_, err := d.applyOnce(ctx, key, spoolTypLLMUsage, func(tx *sql.Tx) error {
		return insertLLMUsageTxContext(ctx, tx, u)
	})
	return err
}

// replaySideCheckpointOnce replays one deferred side-question session checkpoint.
//
// Idempotency is belt-and-braces, and both belts are needed:
//   - the spool_replay_key claim (applyOnce) stops the same entry being applied
//     twice, which is what protects a crash between COMMIT and segment deletion;
//   - SaveSideSnapshot's own `WHERE (run_id,version) < (EXCLUDED.run_id,EXCLUDED.version)`
//     monotonic upsert makes the write order-independent, so a replayed older
//     checkpoint can never overwrite a newer one written after PG came back — the
//     exact race that makes replaying snapshots safe at all.
func (d *DB) replaySideCheckpointOnce(ctx context.Context, key string, s sidequestion.Snapshot) error {
	_, err := d.applyOnce(ctx, key, spoolTypSideCheckpoint, func(tx *sql.Tx) error {
		return saveSideSnapshotTx(ctx, tx, s)
	})
	return err
}

// DeferSideCheckpoint hands a side-question checkpoint that could not be written
// because PostgreSQL is unreachable to the local spool. It is the F291 counterpart
// of the R112 drop path in server/side_questions.go: a checkpoint lost to an
// outage is the whole side conversation's context, so it must not be given up on
// while the row can still be persisted later.
//
// Returns true when the spool took it over — the caller must NOT report it as lost.
// A permanently invalid snapshot (CHECK violation / identity conflict) must never
// reach here: replaying it would fail identically forever, and the spool would
// become a place where bad data hides (see IsUnavailable).
func (d *DB) DeferSideCheckpoint(s sidequestion.Snapshot) bool {
	if d == nil {
		return false
	}
	// The key encodes the snapshot's own identity. Reusing it across a replay of the
	// SAME (run,version) is correct — the business upsert is monotonic anyway — while
	// a different version gets a different key and its own replay claim.
	key := fmt.Sprintf("%s:%s:%d:%d", spoolTypSideCheckpoint, s.Parent.Key(), s.RunID, s.Version)
	handled, _ := d.deferWrite(spoolTypSideCheckpoint, key, spoolSideCheckpointPayload{Snapshot: s})
	return handled
}

// =====================================================================
// 不可用判定
// =====================================================================

// IsUnavailable reports whether err means "PostgreSQL cannot be reached/written
// right now" — the class that must go to the spool instead of being dropped.
//
// It is deliberately a *positive* list of infrastructure failure modes: an FK
// violation or a constraint error is a data problem that a replay would only hit
// again, so those stay on the existing (loudly logged) drop path. That keeps the
// spool from becoming a place where bad data hides.
//
// SQLSTATE is matched through errors.As. The connection-level cases matter just
// as much: when PG stops, the driver reports no PgError at all — it says
// "connection refused" / "broken pipe" / "unexpected EOF". That is exactly the
// R339 case, so those are matched too.
func IsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	// 复用它而不是重写一套嗅探：db/availability.go 的 IsConnUnavailable（F270）已按
	// pgx 的结构化信号（*pgconn.ConnectError / SafeToRetry / driver.ErrBadConn）判定
	// 「连接层面不可用」，并明确处理了 Windows 上 WSAECONNREFUSED=10061 与
	// syscall.ECONNREFUSED 不相等这个坑（只按后者会让保护在 Windows 上静默失效）。
	// 两套判定并存必然漂移，所以这里只补 F275 需要的那条语义差异。
	if IsConnUnavailable(err) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		// 40001 / 55P03 是「现在写不进去、稍后能写进去」的瞬时争用。
		// IsConnUnavailable 刻意不把它们算作连接问题（它们该走调用方原有的重试），
		// 但对 spool 来说「稍后能写进去」就足以决定转存而不是丢弃。
		case "40001", // serialization_failure
			"55P03": // lock_not_available（lock_timeout 到点）
			return true
		}
		// 23503（外键）/ 23505（唯一）/ 22P05（jsonb NUL）等数据问题一律 false：
		// 重放只会再撞一次同样的错，必须留在原来「大声记录后丢弃」的路径上，
		// 否则 spool 会变成藏坏数据的地方。
		return false
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// =====================================================================
// 三个写入函数的事务版本（供重放复用，SQL 与正常写入逐列一致）
//
// 为什么集中在这里而不是改造各自的写入函数：正常写入与重放写入必须写同一批列，
// 但它们的事务边界不同（重放要多一条幂等键守卫）。把 SQL 抽成 tx 版本后，
// 正常路径与重放路径共用它，列漂移的风险只剩一处。
// =====================================================================

func insertActivityTx(tx *sql.Tx, expID int64, a Activity, at time.Time) error {
	return insertActivityTxContext(context.Background(), tx, expID, a, at)
}

func insertActivityTxContext(ctx context.Context, tx *sql.Tx, expID int64, a Activity, at time.Time) error {
	metadata := a.Metadata
	if len(metadata) == 0 {
		metadata = json.RawMessage(`{}`)
	}
	// 与 ExplorationStore.AppendActivity 完全相同的清洗：jsonb 拒绝 \u0000（22P05）。
	metadata = json.RawMessage(jsonbClean(metadata))
	// F372: created_at 显式写入（原缺陷见 replayActivityOnce）。这里必须用
	// COALESCE($16, now())：调用方传零值时退回列默认值，语义与修前逐字一致
	// （正常路径本来就不传时间，由 DEFAULT now() 定）。显式传 NULL 会让
	// created_at 违反 NOT NULL，所以不能在 Go 侧决断，只能在 SQL 侧兜底。
	_, err := tx.ExecContext(ctx, `
INSERT INTO activity(exploration_id, node_id, worker, kind, tool, tool_use_id, is_error, summary, detail, metadata, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, main_seg, created_at)
VALUES ($1,$2,NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),NULLIF($6,''),$7,NULLIF($8,''),NULLIF($9,''),$10,$11,$12,$13,$14,$15,COALESCE($16, now()))`,
		expID, a.NodeID, utf8Clean(a.Worker), utf8Clean(a.Kind), utf8Clean(a.Tool), utf8Clean(a.ToolUseID), a.IsError,
		utf8Clean(a.Summary), utf8Clean(a.Detail), metadata,
		a.InputTokens, a.OutputTokens, a.CacheReadTokens, a.CacheWriteTokens, a.MainSeg,
		nullIfZeroTime(at))
	return err
}

func nullIfZeroTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

func insertToolUsageTx(tx *sql.Tx, u *ToolUsage) error {
	return insertToolUsageTxContext(context.Background(), tx, u)
}

func insertToolUsageTxContext(ctx context.Context, tx *sql.Tx, u *ToolUsage) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO tool_usage(tool_key, agent_key, task_id, exploration_id, intent_id, session_id)
VALUES ($1, NULLIF($2,''), $3, $4, $5, NULLIF($6,''))`,
		u.ToolKey, u.AgentKey, nullIfZero(u.TaskID), nullIfZero(u.ExplorationID),
		nullIfZero(u.IntentID), u.SessionID)
	return err
}

func insertLLMUsageTx(tx *sql.Tx, u *LLMUsage) error {
	return insertLLMUsageTxContext(context.Background(), tx, u)
}

func insertLLMUsageTxContext(ctx context.Context, tx *sql.Tx, u *LLMUsage) error {
	var expID any
	if u.ExplorationID > 0 {
		expID = u.ExplorationID
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO llm_usage(task_id, exploration_id, worker, model, profile_name, latency_ms, input_tokens, output_tokens, cache_read, cache_write, status)
VALUES (NULLIF($1,''),$2,NULLIF($3,''),NULLIF($4,''),NULLIF($5,''),$6,$7,$8,$9,$10,$11)`,
		u.TaskID, expID, u.Worker, u.Model, u.ProfileName,
		u.LatencyMs, u.InputTokens, u.OutputTokens, u.CacheRead, u.CacheWrite, u.Status)
	return err
}
