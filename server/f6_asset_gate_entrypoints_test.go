package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// F6 缺陷 1：POST /api/tasks 建任务时，描述/目标里的 URL 会被 seed() 解析出 host 并
// 直接落库 —— 在描述里写一个 .gov 域名就能直接拿到引擎可用的合法目标。
// 修复后必须「拦被禁止的目标、放正常域名」两向都对。
func TestCreateTaskSeedsOnlyGateAllowedTarget(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	// launchTask 会走 engine.beginTaskOperation，所以必须用 New() 建完整 Server
	// （裸 &Server{m: m} 的 engine 为 nil 会 panic）。
	ctxS, cancelS := context.WithCancel(context.Background())
	td := t.TempDir()
	s := New(ctxS, m, td, td, td)
	quiesceServerOnCleanup(t, s, cancelS)
	stamp := time.Now().UnixNano()
	govHost := fmt.Sprintf("www.f6seed-%d.gov.cn", stamp)
	okHost := fmt.Sprintf("f6seed-ok-%d.example.com", stamp)

	create := func(description, goal string) (int, map[string]any, string) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"description": description, "goal": goal})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/tasks", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		s.createTask(rec, req)
		var out map[string]any
		if rec.Body.Len() > 0 {
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
		}
		return rec.Code, out, rec.Body.String()
	}

	// ---- 1. 描述里写政府域名 → 拒绝建任务，且绝不落库 ----
	code, _, raw := create("评估 http://"+govHost+"/ 的安全性", "完成渗透测试")
	if code != http.StatusForbidden {
		t.Fatalf("描述含 .gov.cn 应返回 403，得到 %d body=%s", code, raw)
	}
	var stored int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1 OR url LIKE $2`, govHost, "%"+govHost+"%").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("被拒任务的目标仍落库 (%d 行)", stored)
	}
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE description LIKE $1`, "%f6seed-"+fmt.Sprint(stamp)+"%").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("被拦的任务仍被创建 (%d 行)", stored)
	}

	// ---- 2. 描述里写正常域名 → 照常建任务，且 seed 落库（核心功能回归保护）----
	code, out, raw := create("评估 https://"+okHost+"/ 的安全性", "完成渗透测试")
	if code != http.StatusCreated {
		t.Fatalf("正常域名应照常建任务，得到 %d body=%s", code, raw)
	}
	taskID, _ := out["id"].(string)
	if taskID == "" {
		t.Fatalf("任务响应缺少 id: %s", raw)
	}
	defer func() {
		if task, ok := m.Task(taskID); ok {
			_, _ = m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true})
		}
	}()
	numericID := mustTaskID(t, taskID)

	// seed 是异步的（launchTask 里 goroutine），轮询等它落库。
	seeded := false
	for i := 0; i < 40; i++ {
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE (domain=$1 OR url LIKE $2) AND $3=ANY(task_ids)`,
			okHost, "%"+okHost+"%", numericID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			seeded = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !seeded {
		t.Fatalf("正常域名的种子资产未落库（核心功能被破坏）: %s", okHost)
	}

	// ---- 3. 无 URL 的普通描述照常建任务（不能被闸门误伤）----
	code, out, raw = create(fmt.Sprintf("纯文本任务 f6seed-%d", stamp), "分析口径")
	if code != http.StatusCreated {
		t.Fatalf("无 URL 的描述应照常建任务，得到 %d body=%s", code, raw)
	}
	if id, _ := out["id"].(string); id != "" {
		defer func() {
			if task, ok := m.Task(id); ok {
				_, _ = m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true})
			}
		}()
	}

	// ---- 4. 变体写法 host 同样被拦（尾点 / 整数 / v4-compatible IPv6）----
	// 默认内置黑名单只有 .gov/.edu 的域名规则，回环/内网要靠 cidr 规则拦；这里临时加一条
	// 全局 cidr（等价于用户已配置「禁止打回环」），验证变体写法确实被归一化后命中。
	loopbackRule, err := pg.CreateAssetInterceptRule("cidr", "127.0.0.0/8", "f6 seed variant test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.DeleteAssetInterceptRule(loopbackRule.ID)
	for _, v := range []string{
		"http://127.0.0.1./x", "http://2130706433./x", "http://0x7f.0.0.1/x", "http://[::7f00:1]/x", "http://[::127.0.0.1]/x",
	} {
		code, _, raw = create("评估 "+v+" 的安全性", "渗透")
		if code != http.StatusForbidden {
			t.Fatalf("变体写法 %s 应被拒绝，得到 %d body=%s", v, code, raw)
		}
	}
}

// F6 缺陷 2：POST /api/tasks/{id}/assets 的 scope 形态。scope 本身就是引擎的合法目标
// 来源，且会 UpsertRootDomain/UpsertIP 写进共享资产库 —— 必须过闸门。
func TestTaskAssetScopeEndpointEnforcesAssetGate(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	s := &Server{m: m}
	stamp := time.Now().UnixNano()

	// 必须经 Manager 建任务：attachTaskAssets 用 s.m.Task(id) 查缓存，直接走 m.pg
	// 建的 task 不在 Manager 缓存里，会先得到 404 而不是闸门的 400。
	task, err := m.CreateTaskWithOptions(fmt.Sprintf("f6 scope ep %d", stamp), "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true})

	govHost := fmt.Sprintf("www.f6scope-%d.gov.cn", stamp)
	okHost := fmt.Sprintf("f6scope-ok-%d.example.com", stamp)

	post := func(payload any) (int, string) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+task.ID+"/assets", bytes.NewReader(raw))
		req.SetPathValue("id", task.ID)
		rec := httptest.NewRecorder()
		s.attachTaskAssets(rec, req)
		return rec.Code, rec.Body.String()
	}
	scopeRows := func() int {
		t.Helper()
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1`, task.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// ---- 1. scope 写政府域名 → 拒绝，资产/task_scope 都不落库 ----
	code, raw := post(map[string]any{"scope": []any{map[string]any{"kind": "domain", "value": govHost}}})
	if code != http.StatusBadRequest {
		t.Fatalf("scope 含 .gov.cn 应返回 400，得到 %d body=%s", code, raw)
	}
	if !strings.Contains(raw, "资产拦截规则") {
		t.Fatalf("拒绝原因应指出资产拦截规则: %s", raw)
	}
	var stored int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, govHost).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("被拒 scope 仍落库 (%d 行)", stored)
	}
	if n := scopeRows(); n != 0 {
		t.Fatalf("被拒 scope 仍写入 task_scope (%d 行)", n)
	}

	// ---- 2. 正常域名 scope 照常可用 ----
	code, raw = post(map[string]any{"scope": []any{map[string]any{"kind": "domain", "value": okHost}}})
	if code != http.StatusOK {
		t.Fatalf("正常 scope 应通过，得到 %d body=%s", code, raw)
	}
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, okHost).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Fatalf("正常 scope 未落库 (%d 行)", stored)
	}
	if n := scopeRows(); n != 1 {
		t.Fatalf("正常 scope 的 task_scope 行数 = %d, want 1", n)
	}

	// ---- 3. 任务白名单经该接口同样生效（白名单也是闸门的一半）----
	allowedPat := fmt.Sprintf(".f6allow-%d.example", stamp)
	if _, err := pg.Assets().CreateTaskInterceptRule(mustTaskID(t, task.ID), "allow", "fuzzy_domain", allowedPat, "f6 allow test", true); err != nil {
		t.Fatal(err)
	}
	outsideHost := fmt.Sprintf("x.f6outside-%d.example", stamp)
	code, raw = post(map[string]any{"scope": []any{map[string]any{"kind": "domain", "value": outsideHost}}})
	if code != http.StatusBadRequest {
		t.Fatalf("不在任务白名单内的 scope 应被拒，得到 %d body=%s", code, raw)
	}
	insideHost := fmt.Sprintf("a.f6allow-%d.example", stamp)
	code, raw = post(map[string]any{"scope": []any{map[string]any{"kind": "domain", "value": insideHost}}})
	if code != http.StatusOK {
		t.Fatalf("命中任务白名单的 scope 应通过，得到 %d body=%s", code, raw)
	}
	// 整批：白名单内 + 白名单外混批 → 整批拒绝。
	code, raw = post(map[string]any{"scope": []any{
		map[string]any{"kind": "domain", "value": insideHost},
		map[string]any{"kind": "domain", "value": fmt.Sprintf("blocked-%d.f6gate.gov.cn", stamp)},
	}})
	if code != http.StatusBadRequest {
		t.Fatalf("混批含越界 scope 应整批拒绝，得到 %d body=%s", code, raw)
	}
}

// F6 缺陷 3：ScopeSentry 同步的 subdomain.ip[] 只判 ips[0]，却逐条 UpsertIP。
// 上游/域控被污染时，数组里第 2 个及之后的 IP（尤其内网/回环）绕过判定落库，
// 而 asset_scope 正是引擎的合法目标来源。
//
// 该测试直接调用 ssIngest（不经过 MCP 网络），聚焦「闸门是否逐条生效」；
// 有任务白名单且只写域名时按 IP 条目判定 = fail-closed（见 ssIngest 注释）。
func TestScopeSentrySubdomainIPArrayEnforcesGatePerEntry(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	as := m.Assets()
	stamp := time.Now().UnixNano()

	// 全局 cidr 拦截规则：模拟「禁止打回环/内网」的基线配置。
	loopback, err := pg.CreateAssetInterceptRule("cidr", "127.0.0.0/8", "f6 sync ip array test", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteAssetInterceptRule(loopback.ID) })

	cleanHost := fmt.Sprintf("f6sync-ok-%d.example.com", stamp)
	cleanIP := fmt.Sprintf("203.0.%d.%d", (stamp/250)%250, stamp%250+1)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%f6sync-ok-"+fmt.Sprint(stamp)+"%")
		_, _ = pg.Exec(`DELETE FROM assets WHERE ip=$1`, cleanIP)
		_, _ = pg.Exec(`DELETE FROM assets WHERE ip='127.0.0.1' AND bound_domains @> ARRAY[$1]::text[]`, cleanHost)
	})

	// ---- 1. 数组第一个 IP 干净、第二个是回环 → 必须拒绝并跳过（不得落库）----
	raw := json.RawMessage(fmt.Sprintf(
		`{"host":%q,"type":"A","value":["x"],"ip":[%q,"127.0.0.1"]}`, cleanHost, cleanIP))
	synced := map[string]int{}
	reason := (&Server{m: m}).ssIngest(as, "subdomain", raw, synced, []db.AssetInterceptRule{loopback}, nil)
	if reason == "" {
		t.Fatalf("数组第二个 IP 是回环时必须拒绝, synced=%v", synced)
	}
	if !strings.Contains(reason, "资产拦截规则") {
		t.Fatalf("拒绝原因应指出资产拦截规则: %s", reason)
	}
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE ip='127.0.0.1' AND bound_domains @> ARRAY[$1]::text[]`, cleanHost).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("被污染的 IP 仍落库 (%d 行)", n)
	}
	// F86 结论（实测）：这条用例里 synced 是空 map —— 记录级闸门（ssIngest 里把
	// BoundDomains=it.IP 一起送判的那次）已经先返回，子域与两个 IP 都没落库。
	// 所以下面这条断言钉住的其实是「整条记录被拒」，而不是「逐条 IP 判定」。
	// 详见 server/f86_scopesentry_ip_test.go 的说明。
	if synced["ip"] != 0 {
		t.Fatalf("被污染的 IP 仍被计入同步计数: %v", synced)
	}

	// ---- 2. 两个 IP 都干净 → 照常逐条落库（正常同步不受影响）----
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE ip=$1`, cleanIP)
	})
	synced = map[string]int{}
	raw = json.RawMessage(fmt.Sprintf(`{"host":%q,"type":"A","value":["x"],"ip":[%q]}`, cleanHost, cleanIP))
	if reason := (&Server{m: m}).ssIngest(as, "subdomain", raw, synced, []db.AssetInterceptRule{loopback}, nil); reason != "" {
		t.Fatalf("干净 IP 不应被拒绝: %s", reason)
	}
	if synced["ip"] != 1 || synced["subdomain"] != 1 {
		t.Fatalf("干净同步计数异常: %v", synced)
	}

	// ---- 3. 任务白名单存在时按 IP 条目判定（fail-closed）----
	// 白名单只写了域名 a.<allowed>，同一个 host 的 IP 条目不能被这条域名规则放行 ——
	// 否则「host 命中白名单」就成了同批任意 IP 的通行证，绕过依然存在。
	task, err := m.CreateTaskWithOptions(fmt.Sprintf("f6 sync allow %d", stamp), "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true})
	allowedPat := fmt.Sprintf(".f6syncallow-%d.example", stamp)
	taskID := mustTaskID(t, task.ID)
	if _, err := pg.Assets().CreateTaskInterceptRule(taskID, "allow", "exact_domain", cleanHost, "f6 allow", true); err != nil {
		t.Fatal(err)
	}
	// 无白名单(0 号任务上下文)时干净 IP 仍照常同步；带白名单时同一目标必须被拒。
	synced = map[string]int{}
	raw = json.RawMessage(fmt.Sprintf(`{"host":%q,"type":"A","value":["x"],"ip":[%q]}`, cleanHost, cleanIP))
	if reason := (&Server{m: m}).ssIngest(as, "subdomain", raw, synced, []db.AssetInterceptRule{loopback}, []db.AssetInterceptRule{
		{Kind: "exact_domain", Pattern: allowedPat, Enabled: true},
	}); reason == "" {
		t.Fatalf("白名单未覆盖该 IP 时应拒绝(fail-closed), synced=%v", synced)
	}
}
