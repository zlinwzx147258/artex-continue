package transcript

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R397 Q1 · 零段之后的**完整合法 JSON 尾段**必须救回来，不能整行丢弃。
//
// 生产实证（`exp14-main` 第 1617 行）：`[2815×0x00][198B 完整合法 JSON]`。
// 零段是撕裂写的空洞，尾段是**写成功但被空洞前缀污染**的那条记录（「继续」消息）。
// 整行丢弃等于把可无损救回的数据一起扔掉。
func TestLoadRecoversTailAfterNulHole(t *testing.T) {
	s := NewStore(t.TempDir())
	path := s.MainPath("tail")

	w := s.NewWriter("tail", "")
	w.RecordMessage(llm.UserText("before"), llm.Usage{})
	// 一行：100 个 NUL + 一条完整合法记录（模拟撕裂写）
	if err := appendRaw(path, strings.Repeat("\x00", 100)+
		`{"uuid":"recovered01","type":"message","message":{"role":"user","content":[{"type":"text","text":"rescued"}]}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	w2 := s.NewWriter("tail", "")
	w2.RecordMessage(llm.UserText("after"), llm.Usage{})

	recs, skipped, err := s.LoadTolerant(path)
	if err != nil {
		t.Fatalf("LoadTolerant: %v", err)
	}
	if skipped != 1 {
		t.Fatalf("应恰好跳过 1 行，实际 %d", skipped)
	}

	// 关键：坏行之后的那条记录必须被救回来。
	msgs, _ := Messages(recs)
	var texts []string
	for _, m := range msgs {
		texts = append(texts, m.Text())
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "rescued") {
		t.Fatalf("零段之后的合法记录没有救回 —— 等于可无损恢复的数据被丢弃：%q", joined)
	}
	if !strings.Contains(joined, "before") || !strings.Contains(joined, "after") {
		t.Fatalf("其余记录被误删：%q", joined)
	}
}

// 反向：零段之后**不是**完整记录时（半条 JSON），不能瞎救。
func TestLoadDoesNotRecoverPartialTail(t *testing.T) {
	s := NewStore(t.TempDir())
	path := s.MainPath("partial")

	w := s.NewWriter("partial", "")
	w.RecordMessage(llm.UserText("ok"), llm.Usage{})
	// 100 个 NUL 之后是**半条** JSON —— 不可解析
	if err := appendRaw(path, strings.Repeat("\x00", 100)+`{"uuid":"half","type":"mess`+"\n"); err != nil {
		t.Fatal(err)
	}

	recs, skipped, err := s.LoadTolerant(path)
	if err != nil {
		t.Fatalf("LoadTolerant: %v", err)
	}
	if skipped != 1 {
		t.Fatalf("应恰好跳过 1 行，实际 %d", skipped)
	}
	// 半条记录不能被当成有效数据。
	if len(recs) != 1 {
		t.Fatalf("半条记录被误当成有效数据：%d 条", len(recs))
	}
}
