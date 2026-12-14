package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// R108 request-body cap probe: two writable notify-channel endpoints and the
// other capped endpoints. Uses the real router + a real JWT; no DB mutation
// beyond the disposable notification_channels row it cleans up.
func TestR108BodyCapProbe(t *testing.T) {
	s, token, cleanup := setupF121(t, "r108 body cap")
	defer cleanup()
	h := s.Handler()

	// 建一个真实渠道，供 PATCH 使用。
	small := `{"name":"r108-cap","kind":"webhook","config":{"url":"https://example.invalid/hook"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/notify/channels", strings.NewReader(small))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Skipf("建渠道失败（%d %s），跳过上限探测", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	defer s.m.pg.Exec(`DELETE FROM notification_channels WHERE id=$1`, created.ID)

	// 超出 64 KiB 的正文（合法 JSON 前缀 + padding）。
	pad := strings.Repeat("A", maxNotifyChannelBodyBytes+4096)
	bigCreate := `{"name":"r108-big","kind":"webhook","config":{"url":"https://example.invalid/hook","pad":"` + pad + `"}}`
	bigPatch := `{"name":"r108-big","config":{"pad":"` + pad + `"}}`

	cases := []struct {
		name string
		m    string
		p    string
		body string
	}{
		{"POST /api/notify/channels", http.MethodPost, "/api/notify/channels", bigCreate},
		{"PATCH /api/notify/channels/{id}", http.MethodPatch, "/api/notify/channels/" + itoa64(created.ID), bigPatch},
		// 该 handler 根本不读请求体（配置从库里取），故无需上限；仅记录事实。
		{"POST /api/notify/channels/{id}/test", http.MethodPost, "/api/notify/channels/" + itoa64(created.ID) + "/test", bigCreate},
	}
	for _, c := range cases {
		r := httptest.NewRequest(c.m, c.p, bytes.NewReader([]byte(c.body)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		rc := httptest.NewRecorder()
		h.ServeHTTP(rc, r)
		body := rc.Body.String()
		verdict := "OK"
		readsBody := !strings.Contains(c.name, "/test")
		if readsBody && rc.Code != http.StatusRequestEntityTooLarge && rc.Code != http.StatusBadRequest {
			verdict = "!! 超大正文未被上限拒绝"
		}
		if !readsBody {
			verdict = "OK：不读 body（无需上限）"
		}
		t.Logf("%-34s body=%dKiB code=%-3d %s resp=%s", c.name, len(c.body)>>10, rc.Code,
			verdict, truncateForLog(body, 90))
		if !strings.HasPrefix(verdict, "OK") {
			t.Errorf("R108: %s 未对该正文施加 %d 字节上限", c.name, maxNotifyChannelBodyBytes)
		}
	}
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [24]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
