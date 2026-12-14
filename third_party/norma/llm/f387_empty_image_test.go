package llm

import (
	"context"
	"strings"
	"testing"
)

// F387/R387 · 空 payload 的图片不得静默消失。
//
// 审计（R387：21 个「决定不发像素」的 return/continue 点逐个过）只找到**一处**真
// 静默丢弃：`turnimages.go` 的 `if img.Data == "" { continue }` —— 它既没进 `skipped`，
// 也没进 `[vision]` 日志，所以**模型和用户都不知道这张图没了**。其余 13 个跳过点要么
// 正确静默（去重、本轮作用域），要么已明确告知（格式/超限/超量都会汇总成 Withheld）。
//
// 生产不可达（chatupload.go 三个 append 分支都带 Note），正因为如此才活到今天：
// 一条没人走的防御性分支。但「今天不可达」不是让将来的调用方去 debug 一张凭空消失的
// 图片的理由 —— 这里每一处其它拒绝都会自报姓名，这一处也必须。
func TestF387EmptyImageIsReportedNotSilentlyDropped(t *testing.T) {
	cfg := Config{BaseURL: "https://f387.example.com", Model: "f387-model"}
	// 一张空 payload、**没有任何 Note** 的图片 —— 修复前它从这里消失得无影无踪。
	ctx := WithTurnImages(context.Background(), []TurnImage{
		{Path: "/w/uploads/empty.png", MediaType: "image/png", Data: ""},
	})

	msgs, out := applyTurnImages(ctx, cfg, []Message{UserText("看这张图 /w/uploads/empty.png")})

	// 1) 不得注入任何图片块（没有像素可发）。
	if out.Attached != 0 {
		t.Fatalf("空 payload 却报告 Attached=%d", out.Attached)
	}
	if HasImageContent(msgs) {
		t.Fatal("空 payload 却注入了图片块")
	}

	// 2) ★ 核心：必须**说出来**。Withheld 非空 = 模型会看到一条说明。
	if out.Withheld == "" {
		t.Fatal("空 payload 的图片被静默丢弃：Withheld 为空，模型不知道该图存在")
	}
	if !strings.Contains(out.Withheld, "/w/uploads/empty.png") {
		t.Fatalf("Withheld 未点名是哪张图：%s", out.Withheld)
	}
	if !strings.Contains(out.Withheld, "为空") {
		t.Fatalf("Withheld 未说明原因（应为内容为空）：%s", out.Withheld)
	}

	// 3) 说明必须真的进了消息，而不只是返回值里有个字符串。
	if !strings.Contains(lastUserText(msgs), "未能随本条消息送达") {
		t.Fatalf("Withheld 没有进到消息里，模型看不到：%v", msgs)
	}
}

// Note 比「内容为空」更具体时，应当采用 Note —— 否则调用方辛苦写的说明被吞掉。
func TestF387EmptyImagePrefersTheSpecificNote(t *testing.T) {
	cfg := Config{BaseURL: "https://f387b.example.com", Model: "f387b-model"}
	ctx := WithTurnImages(context.Background(), []TurnImage{
		{Path: "/w/uploads/big.png", MediaType: "image/png", Data: "", Note: "超过上传上限 20 MiB"},
	})

	_, out := applyTurnImages(ctx, cfg, []Message{UserText("看 /w/uploads/big.png")})

	if !strings.Contains(out.Withheld, "超过上传上限 20 MiB") {
		t.Fatalf("更具体的 Note 被通用措辞覆盖：%s", out.Withheld)
	}
}

// 阴性对照：真正**可发送**的图片不得因为本修复而被报成 Withheld。
func TestF387ValidImageStillAttaches(t *testing.T) {
	cfg := Config{BaseURL: "https://f387c.example.com", Model: "f387c-model"}
	path := "/w/uploads/ok.png"
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})

	msgs, out := applyTurnImages(ctx, cfg, []Message{UserText("看 " + path)})

	if out.Attached != 1 {
		t.Fatalf("有效图片未注入：Attached=%d", out.Attached)
	}
	if out.Withheld != "" {
		t.Fatalf("有效图片被误报为 Withheld：%s", out.Withheld)
	}
	if !HasImageContent(msgs) {
		t.Fatal("有效图片未出现在消息里")
	}
}
