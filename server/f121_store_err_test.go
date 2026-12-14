package server

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F121: writeStoreErr 是 252 处 `writeErr(w, 500, err.Error())` 的统一替换点。
// 这里锁死它的两条不变量：
//  1. 业务 sentinel 的文案逐字节保持（API 契约，用户需要看到）；
//  2. 驱动/未知错误的原文**不得**出现在响应里，但必须出现在服务端日志里。

func decodeErr(t *testing.T, body []byte) string {
	t.Helper()
	var m map[string]string
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是 JSON: %v (%q)", err, body)
	}
	return m["error"]
}

// 说明：日志捕获复用 f110_diskguard_test.go 里既有的 captureLog(t, fn)，
// 不在这里重复声明（它换的是进程级 log 输出，故本文件测试不调用 t.Parallel）。

// 业务 sentinel 必须原样回显 —— 这是契约，改动它属于 API 破坏性变更。
func TestWriteStoreErrKeepsBusinessSentinels(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{"constraint not found", db.ErrConstraintNotFound},
		{"asset intercept rule not found", db.ErrAssetInterceptRuleNotFound},
		{"notification channel not found", db.ErrNotificationChannelNotFound},
		{"llm profile not found", db.ErrLLMProfileNotFound},
		{"notification delivery not retryable", db.ErrNotificationDeliveryNotRetryable},
		{"retest not running", db.ErrRetestNotRunning},
		{"side busy", db.ErrSideBusy},
		{"task category not found", db.ErrTaskCategoryNotFound},
		{"task archive not found", db.ErrTaskArchiveNotFound},
		{"evidence conflict", db.ErrEvidenceConflict},
		// store 层包一层之后仍要命中（errors.Is，不是字符串比较）。
		{"wrapped", fmt.Errorf("delete constraint: %w", db.ErrConstraintNotFound)},
		{"double wrapped", fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", db.ErrConstraintNotFound))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeStoreErr(w, tc.err)

			if w.Code != 500 {
				t.Fatalf("状态码 = %d, 期望 500", w.Code)
			}
			got := decodeErr(t, w.Body.Bytes())
			// 契约：文案必须是 err 自己的文案（sentinel 文本），不是泛化文案。
			if got != tc.err.Error() {
				t.Fatalf("业务错误文案被改写:\n got = %q\nwant = %q", got, tc.err.Error())
			}
			if got == internalErrText {
				t.Fatalf("业务错误被泛化成了 %q", internalErrText)
			}
		})
	}
}

// 驱动/未知错误：响应必须**不含**任何内部细节，但日志必须含。
func TestWriteStoreErrHidesDriverErrors(t *testing.T) {
	// 这些字符串都是 R69 实测在响应里出现过的内部措辞。
	cases := []struct {
		name    string
		err     error
		secrets []string
	}{
		{
			name:    "sql no rows",
			err:     sql.ErrNoRows,
			secrets: []string{"no rows in result set", "sql: "},
		},
		{
			name: "pgx no rows text",
			err:  errors.New("no rows in result set"),
			// 这正是 R69 在 PUT /api/asset-intercept/rules/2147483000 上抓到的原文。
			secrets: []string{"no rows in result set"},
		},
		{
			name: "SQLSTATE check violation",
			err: errors.New(`new row for relation "llm_profiles" violates check constraint ` +
				`"llm_profiles_format_check" (SQLSTATE 23514)`),
			secrets: []string{"SQLSTATE", "llm_profiles", "23514", "violates check constraint"},
		},
		{
			name:    "pq driver text",
			err:     errors.New(`pq: duplicate key value violates unique constraint "tasks_pkey"`),
			secrets: []string{"pq:", "tasks_pkey", "unique constraint"},
		},
		{
			name:    "pgx driver text",
			err:     errors.New("pgx: conn closed"),
			secrets: []string{"pgx:", "conn closed"},
		},
		{
			name:    "connection refused",
			err:     errors.New("dial tcp 127.0.0.1:5432: connect: connection refused"),
			secrets: []string{"5432", "connection refused", "dial tcp"},
		},
		{
			name:    "schema leak",
			err:     errors.New(`column "secret_token" does not exist`),
			secrets: []string{"secret_token", "does not exist"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			lg := captureLog(t, func() { writeStoreErr(w, tc.err) })

			if w.Code != 500 {
				t.Fatalf("状态码 = %d, 期望 500", w.Code)
			}
			body := w.Body.String()
			for _, s := range tc.secrets {
				if strings.Contains(body, s) {
					t.Fatalf("响应泄露了内部细节 %q\nbody = %s", s, body)
				}
			}
			if got := decodeErr(t, w.Body.Bytes()); got != internalErrText {
				t.Fatalf("文案 = %q, 期望泛化文案 %q", got, internalErrText)
			}
			// 细节被「搬走」而不是「丢掉」：服务端日志必须能还原原因。
			if !strings.Contains(lg, tc.err.Error()) {
				t.Fatalf("服务端日志缺少真实原因\nlog = %q\nwant contains %q", lg, tc.err.Error())
			}
			if !strings.Contains(lg, ".go:") {
				t.Fatalf("服务端日志缺少调用点(file:line)\nlog = %q", lg)
			}
		})
	}
}

// 白名单语义：不在 publicErrSentinels 里的错误一律泛化。
// 这条测试防止将来有人「顺手」把新错误加进回显路径。
func TestWriteStoreErrAllowlistIsClosed(t *testing.T) {
	unknown := errors.New("表 asset_intercept_rules 的行已被并发删除")
	w := httptest.NewRecorder()
	lg := captureLog(t, func() { writeStoreErr(w, unknown) })

	body := w.Body.String()
	if strings.Contains(body, "asset_intercept_rules") {
		t.Fatalf("未列入白名单的错误被回显: %s", body)
	}
	if got := decodeErr(t, w.Body.Bytes()); got != internalErrText {
		t.Fatalf("文案 = %q, 期望 %q", got, internalErrText)
	}
	if !strings.Contains(lg, unknown.Error()) {
		t.Fatalf("日志缺少原因: %q", lg)
	}
}

// publicMsg 允许 handler 给更具体的对外措辞 —— 但它同样不能含内部细节。
func TestWriteStoreErrMsgUsesHandlerWording(t *testing.T) {
	w := httptest.NewRecorder()
	lg := captureLog(t, func() {
		writeStoreErrMsg(w, errors.New(`relation "asset_intercept_rules" does not exist`), "读取资产拦截规则失败")
	})

	if got := decodeErr(t, w.Body.Bytes()); got != "读取资产拦截规则失败" {
		t.Fatalf("文案 = %q, 期望 handler 提供的措辞", got)
	}
	if strings.Contains(w.Body.String(), "asset_intercept_rules") {
		t.Fatalf("handler 措辞路径泄露了表名: %s", w.Body.String())
	}
	if !strings.Contains(lg, "asset_intercept_rules") {
		t.Fatalf("日志缺少原因: %q", lg)
	}
}

// nil 必须是无操作：调用方保留既有的 `if err != nil` 形状，不应对 nil 产生响应。
func TestWriteStoreErrNilIsNoop(t *testing.T) {
	w := httptest.NewRecorder()
	writeStoreErr(w, nil)
	if w.Body.Len() != 0 || w.Code != 200 {
		t.Fatalf("nil 产生了输出: code=%d body=%q", w.Code, w.Body.String())
	}
}
