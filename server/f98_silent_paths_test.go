package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// f98LogCapture redirects the std logger into a buffer for the duration of one test.
// seedPythonInterpreter reports through log.Printf, and the point of the assertion is
// WHICH sentence it prints, so the output has to be observable.
func f98LogCapture(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(buf)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})
	return buf
}

// discardWriter is a no-op io.Writer for the log sink under test.
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

var _ io.Writer = discardWriter{}

// =====================================================================
// F98 · R57 §4.8/§4.9/§4.10：另外三处静默路径
//
//   - conversations.go:685 `_, _ = pg.AppendConvActivity(...)`：对话出错步骤落库失败
//     即静默，而它是用户看错误的唯一渠道。
//   - customtool.go:212 `_ = s.m.pg.SetSetting(...)`：写成功才打日志 → 日志称
//     「已检测到 python 解释器」但设置未持久化。
//   - assets.go:667 `_ = as.SetTaskAssetSource(...)`：批量登记时来源标注失败无痕，
//     响应只报成功项 → 资产「来源」列后查为空白。
//
// 三处的共同判据：失败必须让**调用方/操作者**能知道，而不只是多一行日志。
// =====================================================================

// TestF98InsertAssetsReportsSourceFailure 是 assets.go 的判据。
//
// 注入方式：task_assets 表改名，让 SetTaskAssetSource（写 task_assets）单独失败，
// 而资产本身照常入库 —— 这正是 R57 描述的形态（响应报成功、来源列空白）。
// 断言：该条以显式错误上报，且错误文案说明资产已入库（可从响应里区分两件事）。
func TestF98InsertAssetsReportsSourceFailure(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	task, err := m.CreateTask("f98 source fail", "source fail", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()
	taskID, _ := parseTaskID(task.ID)

	body := `{"task_id":` + strconv.FormatInt(taskID, 10) + `,"assets":[{"type":"root_domain","domain":"f98-source-fail.example"}]}`
	// 注入必须**只**打断 SetTaskAssetSource（写 task_asset_links），不能连资产入库一起
	// 打断 —— 否则测的是「插入失败」而不是 R57 的形态（响应报成功、来源列空白）。
	// assets 上的 trg_assets_task_links 会在插入时同步写 task_asset_links，所以改表名
	// 之前必须先停用它，恢复时再启用。
	if _, err := m.pg.Exec(`ALTER TABLE assets DISABLE TRIGGER trg_assets_task_links`); err != nil {
		t.Fatalf("无法停用同步触发器: %v", err)
	}
	if _, err := m.pg.Exec(`ALTER TABLE task_asset_links RENAME TO task_asset_links_f98_broken`); err != nil {
		_, _ = m.pg.Exec(`ALTER TABLE assets ENABLE TRIGGER trg_assets_task_links`)
		t.Fatalf("无法注入失败（改表名）: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := m.pg.Exec(`ALTER TABLE task_asset_links_f98_broken RENAME TO task_asset_links`); err != nil {
			t.Fatalf("恢复 task_asset_links 失败，后续用例会全线报错: %v", err)
		}
		if _, err := m.pg.Exec(`ALTER TABLE assets ENABLE TRIGGER trg_assets_task_links`); err != nil {
			t.Fatalf("恢复同步触发器失败: %v", err)
		}
	}
	defer restore()

	s := &Server{m: m}
	rec := httptest.NewRecorder()
	s.insertAssets(rec, httptest.NewRequest(http.MethodPost, "/api/assets", strings.NewReader(body)))
	restore()

	if rec.Code != http.StatusOK {
		t.Fatalf("资产本身应照常入库（status=%d body=%s）", rec.Code, rec.Body.String())
	}
	var out struct {
		Results []struct {
			Index int   `json:"index"`
			ID    int64 `json:"id"`
		} `json:"results"`
		Errors []struct {
			Index int    `json:"index"`
			Error string `json:"error"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应失败: %v (%s)", err, rec.Body.String())
	}
	if len(out.Results) != 1 {
		t.Fatalf("资产应已入库并出现在 results，实际 %+v", out.Results)
	}
	if len(out.Errors) == 0 {
		t.Fatal("task_assets 写入失败却没有任何错误上报：响应只报成功项，来源列后查为空白（R57 缺陷 10）")
	}
	if !strings.Contains(out.Errors[0].Error, "资产已入库") {
		t.Fatalf("错误文案未说明资产已入库（调用方会以为整条失败并重试）: %q", out.Errors[0].Error)
	}
	if out.Errors[0].Index != 0 {
		t.Fatalf("错误应指向第 0 条，实际 %d", out.Errors[0].Index)
	}
}

// TestF98ConversationFailureStepIsRetriedAndReported 是 conversations.go 的判据。
//
// 注入方式：conversation_activities 表改名，让出错步骤写入失败；断言
// appendConvErrorStep 会重试并返回错误（而不是被丢弃），且失败会被升级为会话级
// 可见标记 —— 用户不会只看到「对话结束、无输出」而没有任何原因线索。
func TestF98ConversationFailureStepIsRetriedAndReported(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	c, err := m.pg.CreateConversation("mainagent", "f98 conv fail", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.pg.DeleteConversation(c.ID) }()

	s := &Server{m: m}
	rec := db.Activity{Worker: "mainagent", Kind: "text", IsError: true, Summary: "（出错：boom）", Detail: "boom"}

	// 表在 → 正常写入，返回 nil。
	if err := s.appendConvErrorStep(m.pg, c, rec); err != nil {
		t.Fatalf("正常路径不应报错: %v", err)
	}
	var n int
	if err := m.pg.QueryRow(`SELECT COUNT(*) FROM conversation_activities WHERE conversation_id=$1 AND is_error`, c.ID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("出错步骤应落库 1 行，实际 %d", n)
	}

	// 表被改名 → 必须返回错误（旧实现把它丢了），并且升级为会话标题标记。
	if _, err := m.pg.Exec(`ALTER TABLE conversation_activities RENAME TO conversation_activities_f98_broken`); err != nil {
		t.Fatalf("无法注入失败: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := m.pg.Exec(`ALTER TABLE conversation_activities_f98_broken RENAME TO conversation_activities`); err != nil {
			t.Fatalf("恢复表失败: %v", err)
		}
	}
	defer restore()

	if err := s.appendConvErrorStep(m.pg, c, rec); err == nil {
		t.Fatal("出错步骤写入失败必须返回错误（旧实现 `_, _ =` 直接丢弃 → 用户看不到任何原因）")
	}
	s.markConversationTurnFailure(m.pg, c, "测试注入的写入失败")
	restore()

	got, err := m.pg.GetConversation(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("会话不见了")
	}
	if !strings.Contains(got.Title, "（异常）") {
		t.Fatalf("失败未在会话上留下可见标记，用户只看到「对话结束、无输出」: title=%q", got.Title)
	}
}

// TestF98SeedPythonInterpreterReportsPersistenceFailure 是 customtool.go 的判据。
//
// 注入方式：settings 表改名，让 SetSetting 失败。旧实现会照样打「自动检测到 python
// 解释器」——日志声称已检测而设置未持久化。新实现在失败时输出的是带失败原因的行。
// 这里通过捕获 log 输出断言文案不再声称成功（后缀「并已保存」只在成功时出现）。
func TestF98SeedPythonInterpreterReportsPersistenceFailure(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	s := &Server{m: m}
	// 清掉可能已存在的设置，让 seed 真的走到检测分支。
	_, _ = m.pg.Exec(`DELETE FROM settings WHERE key=$1`, settingPythonInterp)

	buf := f98LogCapture(t)
	if _, err := m.pg.Exec(`ALTER TABLE settings RENAME TO settings_f98_broken`); err != nil {
		t.Fatalf("无法注入失败（改表名）: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := m.pg.Exec(`ALTER TABLE settings_f98_broken RENAME TO settings`); err != nil {
			t.Fatalf("恢复 settings 失败: %v", err)
		}
	}
	defer restore()

	s.seedPythonInterpreter()
	restore()
	out := buf.String()

	if strings.Contains(out, "并已保存") {
		t.Fatalf("SetSetting 失败时日志不得声称已保存: %q", out)
	}
	// 只有检测到解释器时才会有输出；没有解释器的环境下这条断言跳过（不算失败）。
	if strings.Contains(out, "自动检测到 python 解释器") {
		if !strings.Contains(out, "未能持久化") {
			t.Fatalf("持久化失败未被说明（旧实现的问题：日志称已检测、设置却未落库）: %q", out)
		}
	} else {
		t.Skip("本机未检测到 python 解释器，无法断言持久化失败分支")
	}
}

// TestF98LogsHistoryReturnsDropped 是缺陷 2 的后端一半：/api/logs/history 必须也
// 回传丢弃计数，否则翻页时看不到断档的另一半（DB 通道丢的行根本不在库里）。
func TestF98LogsHistoryReturnsDropped(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	prev := logSink
	tmp := &logSinkT{cap: 4, subs: map[chan LogLine]struct{}{}, out: discardWriter{}}
	logSink = tmp
	defer func() { logSink = prev }()
	for i := 0; i < 10; i++ { // cap=4 → 必然产生 ring 丢弃计数
		tmp.add(LogLine{TS: "2026-01-01T00:00:00Z", Level: "info", Tag: "engine", Text: "x"})
	}
	wantRing, _, _ := tmp.Dropped()
	if wantRing == 0 {
		t.Fatal("前置条件不成立：没有产生 ring 丢弃计数")
	}

	s := &Server{m: m}
	for _, tc := range []struct{ name, url string }{
		{"history", "/api/logs/history?limit=10"},
		{"snapshot", "/api/logs?limit=10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if tc.name == "history" {
				s.getLogsHistory(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
			} else {
				s.getLogs(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
			}
			var out struct {
				Dropped map[string]uint64 `json:"dropped"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("解析响应失败: %v (%s)", err, rec.Body.String())
			}
			if out.Dropped == nil {
				t.Fatalf("%s 未回传 dropped：断档不可见（R57 缺陷 4）: %s", tc.name, rec.Body.String())
			}
			for _, k := range []string{"ring", "sub", "db"} {
				if _, ok := out.Dropped[k]; !ok {
					t.Fatalf("%s 的 dropped 缺少键 %q: %v", tc.name, k, out.Dropped)
				}
			}
			if out.Dropped["ring"] != wantRing {
				t.Fatalf("%s 的 dropped.ring=%d，应为 %d", tc.name, out.Dropped["ring"], wantRing)
			}
		})
	}
}
