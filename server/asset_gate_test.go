package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// postAssets calls the POST /api/assets handler directly and returns status + decoded body.
func postAssets(t *testing.T, s *Server, payload any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.insertAssets(rec, httptest.NewRequest(http.MethodPost, "/api/assets", strings.NewReader(string(raw))))
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response: %v (raw=%s)", err, rec.Body.String())
		}
	}
	return rec.Code, out
}

// TestInsertAssetsEndpointEnforcesAssetGate 覆盖问题 1：POST /api/assets 必须先过资产闸门
// （与 agent 侧同源判定），且正常资产照常通过。任何一条资产被拒 → 整批不落库。
func TestInsertAssetsEndpointEnforcesAssetGate(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	pg := m.pg
	as := m.Assets()
	s := &Server{m: m}
	stamp := time.Now().UnixNano()

	// ---- 1. 政府域名类资产必须被拒（fuzzy_domain），且不得落库 ----
	pat := fmt.Sprintf(".gate-%d.gov.cn", stamp)
	host := "www.gate-" + fmt.Sprint(stamp) + ".gov.cn"
	rule, err := pg.CreateAssetInterceptRule("fuzzy_domain", pat, "s1 server gate test", true)
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	defer pg.DeleteAssetInterceptRule(rule.ID)

	code, body := postAssets(t, s, map[string]any{
		"assets": []any{map[string]any{"type": "root_domain", "domain": host}},
	})
	if code != http.StatusForbidden {
		t.Fatalf("被拦截的资产应返回 403，得到 %d body=%v", code, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "资产拦截规则") {
		t.Fatalf("403 应带清晰中文原因，得到 %v", body)
	}
	var stored int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, host).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("被拦截的资产仍落库 (%d 行)", stored)
	}

	// ---- 2. 整数写法 host 不能绕过 CIDR 规则（URL 归一化必须与 agent 侧同源）----
	// 100.66.0.0 = (100<<24)|(66<<16) = 1682046976，http://1682046976/ 与 http://100.66.0.0/ 等价。
	// F52: 这条规则原先写的是 198.51.100.0/24（TEST-NET-2），而 agent/insert_assets_test.go、
	// db/assets_test.go、db/company_scope_test.go、db/notification_test.go 都把该段当作
	// 「应当放行」的地址。闸门是「命中即拒绝」，规则表又跨包共享，于是本规则一旦因进程被
	// kill 而残留，那些放行断言就会被拦下。改用 100.66.0.0/24：全仓唯一引用本测试。
	// （只把 /24 换成 /32 解决不了问题 —— cidr 判定是 net.IPNet.Contains，/24 依然覆盖
	//  别人 /32 的放行地址；必须换成没有任何放行断言使用的网段。）
	// 注意：整数写法必须与上面的网段精确对应，写错会静默变成「没命中」而不是报错。
	cidrRule, err := pg.CreateAssetInterceptRule("cidr", "100.66.0.0/24", "s1 cidr gate test", true)
	if err != nil {
		t.Fatalf("create cidr rule: %v", err)
	}
	defer pg.DeleteAssetInterceptRule(cidrRule.ID)

	code, body = postAssets(t, s, map[string]any{
		"assets": []any{map[string]any{"type": "service", "url": "http://1682046976/secret"}},
	})
	if code != http.StatusForbidden {
		t.Fatalf("整数写法 host 命中 CIDR 应返回 403，得到 %d body=%v", code, body)
	}
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE url LIKE $1`, "%1682046976%").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("整数写法 host 的资产仍落库 (%d 行)", stored)
	}

	// ---- 3. 正常资产照常通过 ----
	okHost := fmt.Sprintf("gate-ok-%d.example.com", stamp)
	code, body = postAssets(t, s, map[string]any{
		"assets": []any{map[string]any{"type": "root_domain", "domain": okHost}},
	})
	if code != http.StatusOK {
		t.Fatalf("正常资产应通过，得到 %d body=%v", code, body)
	}
	results, _ := body["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("正常资产应写入 1 条，得到 %v (errors=%v)", body["results"], body["errors"])
	}
	defer pg.Exec(`DELETE FROM assets WHERE domain=$1`, okHost)
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, okHost).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Fatalf("正常资产未落库 (%d 行)", stored)
	}

	// ---- 4. 任务级白名单经该接口同样生效 ----
	task, err := pg.CreateTaskWithOptions("s1 gate test", "s1 gate test", db.TaskCreateOptions{})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	defer pg.DeleteTaskCascade(task.ID, false, false)

	allowedPat := fmt.Sprintf(".gate-allow-%d.example", stamp)
	if _, err := as.CreateTaskInterceptRule(task.ID, "allow", "fuzzy_domain", allowedPat, "s1 allow test", true); err != nil {
		t.Fatalf("create allow rule: %v", err)
	}
	allowedHost := fmt.Sprintf("a.gate-allow-%d.example", stamp)
	code, body = postAssets(t, s, map[string]any{
		"task_id": task.ID,
		"assets":  []any{map[string]any{"type": "root_domain", "domain": allowedHost}},
	})
	if code != http.StatusOK {
		t.Fatalf("命中任务白名单的资产应通过，得到 %d body=%v", code, body)
	}
	defer pg.Exec(`DELETE FROM assets WHERE domain=$1`, allowedHost)

	deniedHost := fmt.Sprintf("b.gate-denied-%d.example", stamp)
	code, body = postAssets(t, s, map[string]any{
		"task_id": task.ID,
		"assets":  []any{map[string]any{"type": "root_domain", "domain": deniedHost}},
	})
	if code != http.StatusForbidden {
		t.Fatalf("不在任务白名单内的资产应返回 403，得到 %d body=%v", code, body)
	}
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, deniedHost).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("不在白名单的资产仍落库 (%d 行)", stored)
	}
}

// TestBuiltinAssetBlocklistRejectsGovCn 断言内置黑名单（.gov.cn/.edu）确实存在于规则表，
// 且经共享闸门判定能拦住 —— 这是服务端闸门真正挡住的依据，而不是只挡测试自建的规则。
// 纯内存判定，不写库，不影响并发测试。
func TestBuiltinAssetBlocklistRejectsGovCn(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	block, allow, err := m.Assets().AssetGateRules(0)
	if err != nil {
		t.Fatalf("load gate rules: %v", err)
	}
	if len(block) == 0 {
		t.Fatal("全局拦截规则为空：内置黑名单缺失，闸门形同虚设")
	}
	hasBuiltin := false
	for _, r := range block {
		if r.Builtin && strings.Contains(r.Pattern, ".gov") {
			hasBuiltin = true
		}
	}
	if !hasBuiltin {
		t.Fatal("未找到内置 .gov 拦截规则")
	}
	for _, host := range []string{"www.beijing.gov.cn", "mit.edu"} {
		d := db.EvaluateAssetGate(block, allow, []string{host}, nil, nil)
		if d.Allowed {
			t.Fatalf("内置黑名单未拦住 %s", host)
		}
	}
	// 正常目标不受影响。
	if d := db.EvaluateAssetGate(block, allow, []string{fmt.Sprintf("ok-%d.example.com", time.Now().UnixNano())}, nil, nil); !d.Allowed {
		t.Fatalf("正常域名被误拦: %s", d.Reason)
	}
}
