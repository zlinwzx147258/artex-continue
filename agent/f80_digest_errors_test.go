package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F80: expand_digest 的参数解析错误以前被 `_ =` 丢弃，in.ID 保持 0 并一路走到
// resolveDigest(0)，对外回一句「#0 不是 digest 节点」——把「输入坏了」误报成
// 「节点不存在」，LLM 会据此换一个 id 重试而不是修正入参。这里锁定二者可区分。
func TestF80ExpandDigestRejectsMalformedInput(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	// writeExpTool 走 needExploration 守卫，必须先有真实探索图上下文才轮到参数校验。
	task, err := d.CreateTaskWithOptions("f80 digest args", "malformed expand_digest input", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

	tools := NewToolSet(d.Exploration(task.ExplorationID), "planner")
	tools.SetTaskID(task.ID)

	res, err := tools.expandDigest().Call(context.Background(), json.RawMessage(`{"id":`), nil)
	if err != nil {
		t.Fatalf("tool returned transport error: %v", err)
	}
	body := res.Flatten()
	if !strings.Contains(body, "invalid input") {
		t.Fatalf("malformed JSON should report invalid input, got %q", body)
	}
	if strings.Contains(body, "不是 digest 节点") {
		t.Fatalf("malformed JSON must not be reported as a missing node, got %q", body)
	}
}

// F80: digestMemberEntry 现在把「读失败」与「节点不存在」分开返回。节点确实不
// 存在（GetNode 返回 nil,nil）时必须仍是 missing，而不是包装成错误——否则
// expand_digest 会把正常的「成员已被删除」说成数据库故障。
func TestF80DigestMemberEntryMissingStaysMissing(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTaskWithOptions("f80 digest member", "missing member entry", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

	tools := NewToolSet(d.Exploration(task.ExplorationID), "planner")
	tools.SetTaskID(task.ID)

	entry, err := tools.digestMemberEntry(d.Exploration(task.ExplorationID), 1<<62)
	if err != nil {
		t.Fatalf("absent node must not be an error, got %v", err)
	}
	if missing, _ := entry["missing"].(bool); !missing {
		t.Fatalf("absent node should report missing=true, got %#v", entry)
	}
}
