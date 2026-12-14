package server

import (
	"bytes"
	"strings"
	"testing"
)

// newTestSink builds a sink that does not touch the global one (and therefore
// does not need a DB): stderr passthrough goes to a buffer.
func newTestSink() (*logSinkT, *bytes.Buffer) {
	out := &bytes.Buffer{}
	return &logSinkT{cap: 64, subs: map[chan LogLine]struct{}{}, out: out}, out
}

// TestLogSinkWriteRedactsRingAndPassesStderrThrough 是本组修复的核心断言：
// log.SetOutput(logSink) 捕获的**每一行**标准日志都会经 parseLog 进 ring、落
// server_logs 并经 SSE 推给前端，所以在那里套一层脱敏后，凭据不能再进 ring；
// 而写本机终端的那份必须保持逐字节一致（运维/脚本依赖现有输出）。
func TestLogSinkWriteRedactsRingAndPassesStderrThrough(t *testing.T) {
	const secret = "s3cret-R10"
	line := "2026/11/13 10:44:21 [llm] 请求失败 (dsn=postgres://artex:" + secret + "@127.0.0.1:5432/x)\n"
	raw := "[llm] 请求失败 (dsn=postgres://artex:" + secret + "@127.0.0.1:5432/x)"

	s, out := newTestSink()
	if _, err := s.Write([]byte(line)); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// stderr 逐字节保留（含时间戳前缀与换行）。
	if out.String() != line {
		t.Errorf("stderr passthrough 被改动:\n got %q\nwant %q", out.String(), line)
	}

	lines, _ := s.recent(0, 10)
	if len(lines) != 1 {
		t.Fatalf("ring 有 %d 行，期望 1", len(lines))
	}
	got := lines[0]
	if strings.Contains(got.Text, secret) {
		t.Errorf("ring 中的日志仍含明文凭据: %q", got.Text)
	}
	// ring 里只剩脱敏后的形式。注意 `dsn=` 的 value 被**整段**掩掉（关键字规则的
	// 既有行为：DSN 一律不复述），所以这里只断言凭据消失 + 周边文本保留。
	if !strings.Contains(got.Text, "dsn=") {
		t.Errorf("ring 文本丢了 dsn= 这个线索: %q", got.Text)
	}
	// 除凭据外必须原样可见：tag 与正文都要留。
	if got.Tag != "llm" || !strings.Contains(got.Text, "请求失败") {
		t.Errorf("脱敏改动了非敏感内容: tag=%q text=%q", got.Tag, got.Text)
	}
	if raw == got.Text {
		t.Error("测试用例本身没有覆盖脱敏（原文与输出相同）")
	}
}

// TestLogSinkWriteRedactsSSESubscribers 确认推送路径同样干净：订阅者拿到的
// LogLine 就是 add() 里入队的那份，不能绕过 parseLog 的脱敏。
func TestLogSinkWriteRedactsSSESubscribers(t *testing.T) {
	const secret = "sk-live-abc123"
	s, _ := newTestSink()
	ch, unsub := s.subscribe()
	defer unsub()

	s.Write([]byte("[mcp] 探测携带 Authorization: Bearer " + secret + "\n"))

	select {
	case l := <-ch:
		if strings.Contains(l.Text, secret) {
			t.Errorf("SSE 推送仍含明文凭据: %q", l.Text)
		}
		if !strings.Contains(l.Text, "Authorization:") {
			t.Errorf("脱敏抹掉了头名，排障信息丢失: %q", l.Text)
		}
	default:
		t.Fatal("订阅者没有收到日志行")
	}
}

// TestParseLogKeepsNormalLinesVerbatim 防「脱敏毁日志」：这套规则对所有捕获日志
// 生效（233 处 log.Printf），任何误伤都会让 /logs 页面失去排障价值。这里固定住
// 每类常见行必须逐字不变。
func TestParseLogKeepsNormalLinesVerbatim(t *testing.T) {
	unchanged := []string{
		"[planner] 步骤 3/7 完成",
		"[db] 连接池 stats: idle=3 inuse=1",
		"[agent] model: gpt-4o-mini",
		"[enrich] 队列已满，丢弃任务 kind=1 id=42",
		"[server] 监听 127.0.0.1:8080",
		"[planner] max_tokens=4096 output_tokens=128",
		"[guard] tool_key=sqlmap 允许执行",
		"[auth] authentication_method=jwt",
	}
	for _, in := range unchanged {
		if got := parseLog(in); got.Text != in {
			t.Errorf("parseLog(%q).Text = %q，非敏感日志被改动", in, got.Text)
		}
	}
}

// TestParseLogPreservesLevelAndTagAfterRedaction 锁定一个容易回退的细节：等级与
// tag 必须从**原始**文本推导。若先脱敏再判定，`[auth] 登录失败` 这类行的
// 关键词（失败/error）可能落在被掩掉的片段里，等级就会从 error 掉回 info，
// /logs 页面的错误过滤随之失效。
func TestParseLogPreservesLevelAndTagAfterRedaction(t *testing.T) {
	cases := []struct {
		in    string
		level string
		tag   string
	}{
		{"[auth] 登录失败 password=wrong-pass", "error", "auth"},
		{"[llm] error: upstream 401 Authorization: Bearer sk-x", "error", "llm"},
		// 注意这里刻意用「禁用」而不是「队列已满」：levelOf 的 warn 关键词是
		// 禁用/skip，`已满` 本来就不在 warn 表里（与脱敏无关）。
		{"[enrich] dnsx 初始化失败，DNS 解析停用 token=x", "error", "enrich"},
		{"[config] 代理已禁用 authorization=Bearer sk-y", "warn", "config"},
		{"[planner] 步骤 1/7 开始", "info", "planner"},
		{"没有 tag 的一行 password=p", "info", ""},
	}
	for _, c := range cases {
		got := parseLog(c.in)
		if got.Level != c.level {
			t.Errorf("parseLog(%q).Level = %q，期望 %q", c.in, got.Level, c.level)
		}
		if got.Tag != c.tag {
			t.Errorf("parseLog(%q).Tag = %q，期望 %q", c.in, got.Tag, c.tag)
		}
	}
}

// TestParseLogRedactsHeaderAndCookieShapes 覆盖 R10 实测「完全不掩码」的头部文本
// 形态在 logsink 这条真实路径上的表现（不只是 config 包内的单元断言）。
func TestParseLogRedactsHeaderAndCookieShapes(t *testing.T) {
	cases := []struct{ in, secret string }{
		{"[http] Authorization: Bearer sk-live-1", "sk-live-1"},
		{"[http] x-api-key: sk-live-2", "sk-live-2"},
		{"[auth] Set-Cookie: session=sk-live-3; HttpOnly", "sk-live-3"},
		{"[proxy] proxy-authorization: Basic sk-live-4", "sk-live-4"},
		{"[http] Cookie: artex_token=sk-live-5", "sk-live-5"},
	}
	for _, c := range cases {
		got := parseLog(c.in)
		if strings.Contains(got.Text, c.secret) {
			t.Errorf("parseLog(%q).Text = %q，凭据仍为明文", c.in, got.Text)
		}
	}
}
