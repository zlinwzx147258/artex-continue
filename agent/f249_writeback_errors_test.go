package agent

// F249 (R296) — `other_writeback_errors` counted normal, non-write-back tool
// failures as write-back errors.
//
// R296's evidence was arithmetic: `other_writeback_errors=3` sat in the same log
// window as "写回 事实3", and `=1` next to "写回 事实2". Those two numbers are not
// connected by any code path — the counter reads the harness's IsError boolean and
// never parses the result text or the write-back breakdown ("事实3 资产0 漏洞0" is
// built by WriteCounts.String() in tools.go, which the observer never calls). The
// real coincidence is that a busy run does a lot of Bash/Write work, so its error
// count grows roughly with its length — and record_fact succeeded throughout.
//
// The actual defect: observeToolResult counted `otherErr++` for ANY name that was
// not report_finding, so Bash / Write / Edit / TaskStop / TaskOutput failures all
// landed in a counter named `other_writeback_errors`. These tests pin the fix:
// only a genuine non-finding WRITE-BACK tool, and only when IsError is true.

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/harness"
)

// ① RED case, stated as the fix demands it: a HEALTHY record_fact run — the tool
// succeeded and the run wrote back "事实3" — must leave other_writeback_errors at 0.
//
// This is R296's own scenario. Before the fix the counter was inflated by the
// shell errors such a long run accumulates, not by record_fact, so the test
// exercises both halves of the truth: successful record_fact does not increment
// (it is IsError=false), and unrelated failures named in the same run cannot
// either (they are not write-backs).
func TestF249HealthyRecordFactRunCountsNoWritebackError(t *testing.T) {
	tally := &f239Tally{}

	// The three facts of "写回 事实3" land — successful write-backs.
	for i := 0; i < 3; i++ {
		tally.observeToolUse("record_fact")
		tally.observeToolResult("record_fact", false, "fact recorded: 26000")
	}
	// The same run also did the shell/editor work that makes a 3-fact run possible.
	// These are what the old blacklist counted as "write-back errors".
	for _, name := range []string{"Bash", "Bash", "Write", "Edit", "TaskStop", "TaskOutput"} {
		tally.observeToolUse(name)
		tally.observeToolResult(name, true, "tool execution interrupted")
	}

	if tally.created != 0 {
		t.Fatalf("record_fact 不是 finding，created 必须为 0，实际 %d", tally.created)
	}
	if tally.otherErr != 0 {
		t.Fatalf("正常的 record_fact + 无关 Bash/Write 失败不得计入 other_writeback_errors，实际 %d", tally.otherErr)
	}

	// And the ledger line must say 0, because that line is what R296 read.
	l := f248NewF239Ledger(t)
	line, _, _ := l.observeRun(f239Run{expID: 1, intentID: 9, reason: harness.ReasonCompleted}, tally)
	if !strings.Contains(line, "other_writeback_errors=0") {
		t.Fatalf("正常写回 run 的台账行必须写 other_writeback_errors=0，实际 %s", line)
	}
	if w, _ := l.snapshot(1); w.otherRejected != 0 {
		t.Fatalf("累计窗口也不得吸收无关失败，实际 %d", w.otherRejected)
	}
}

// ② A genuine write-back error MUST still increment — the fix must not be a
// blanket suppression that makes the counter永远 = 0.
func TestF249RealWritebackErrorStillIncrements(t *testing.T) {
	cases := []string{"record_fact", "insert_assets", "add_intent", "prove_goal"}
	for _, name := range cases {
		tally := &f239Tally{}
		tally.observeToolUse(name)
		tally.observeToolResult(name, true, "tool execution interrupted")
		if tally.otherErr != 1 {
			t.Errorf("%s 真 error 必须计入 other_writeback_errors，实际 %d", name, tally.otherErr)
		}
	}
}

// ③ report_finding is NOT an "other" write-back: it has its own counters, and
// double-counting it would corrupt both the rejection story and this one.
func TestF249ReportFindingErrorDoesNotCountAsOther(t *testing.T) {
	tally := &f239Tally{}
	tally.observeToolUse("report_finding")
	tally.observeToolResult("report_finding", true, "tool execution interrupted")

	if tally.findingErr != 1 {
		t.Fatalf("report_finding 失败必须计入 findingErr，实际 %d", tally.findingErr)
	}
	if tally.otherErr != 0 {
		t.Fatalf("report_finding 不得同时计入 other_writeback_errors（重复计数），实际 %d", tally.otherErr)
	}
}

// ④⑤ Successful write-backs of either kind never increment: the counter is about
// ERRORS, and a whitelist keyed on the name alone would turn "写回 事实3" into 3.
func TestF249SuccessfulWritebacksNeverIncrement(t *testing.T) {
	for _, name := range []string{
		"report_finding", "insert_assets", "record_fact", "add_intent", "prove_goal",
	} {
		tally := &f239Tally{}
		for i := 0; i < 3; i++ {
			tally.observeToolUse(name)
			tally.observeToolResult(name, false, "fact recorded: 1")
		}
		if tally.otherErr != 0 {
			t.Errorf("成功的 %s 不得计入 other_writeback_errors，实际 %d", name, tally.otherErr)
		}
	}
}

// ⑥ The counter must not be inflated by a result whose tool name is unknown or
// empty (a result arriving without its tool_use). Whitelist semantics: unrecognised
// ⇒ not a write-back.
func TestF249UnknownOrEmptyToolNameIsNotAWriteback(t *testing.T) {
	tally := &f239Tally{}
	for _, name := range []string{"", "node_detail", "list_facts", "traffic_search", "ls", "BASH"} {
		tally.observeToolResult(name, true, "boom")
	}
	if tally.otherErr != 0 {
		t.Fatalf("未知/空工具名不得计入 other_writeback_errors，实际 %d", tally.otherErr)
	}
}

// ⑦ No text parsing: a result whose payload literally contains numbers must not
// move the counter. Guards the exact wrong fix — extracting "3" out of a text like
// "写回 事实3" or out of a JSON body.
func TestF249NoNumberIsEverParsedFromResultText(t *testing.T) {
	tally := &f239Tally{}
	// Success result whose TEXT carries the write-back breakdown and a count of
	// errors. If anything parsed this, otherErr would jump.
	tally.observeToolResult("record_fact", false, "写回 事实3 资产0 漏洞0 errors:3")
	if tally.otherErr != 0 {
		t.Fatalf("成功结果文本里的数字不得进入计数，实际 %d", tally.otherErr)
	}
	// An errored write-back counts exactly ONCE regardless of how many digits its
	// message contains.
	tally.observeToolResult("record_fact", true, `{"errors":[1,2,3]} 5 errors, 事实3`)
	if tally.otherErr != 1 {
		t.Fatalf("一次错误写回必须只计 1，且不解析文本数字，实际 %d", tally.otherErr)
	}
}

// ⑧ The set of counted tools is derived from the F243 wrap-up table, so the two
// cannot drift. A future write-back added to that table is counted automatically.
func TestF249WritebackToolSetDerivesFromWrapupTable(t *testing.T) {
	for agentKey, tools := range wrapupWritebackToolsByAgent {
		for _, name := range tools {
			if name == reportFindingTool {
				if f239OtherWritebackTools[name] {
					t.Errorf("[%s] report_finding 不得出现在 other 集合里（它有独立计数）", agentKey)
				}
				continue
			}
			if !f239OtherWritebackTools[name] {
				t.Errorf("[%s] 收尾写回工具 %q 必须被 other_writeback_errors 统计", agentKey, name)
			}
		}
	}
	// A plain shell failure is the R296 false positive; it must never be in the set.
	for _, name := range []string{"Bash", "Write", "Edit", "TaskStop", "TaskOutput", ""} {
		if f239OtherWritebackTools[name] {
			t.Errorf("%q 不是写回工具，不得进入 other 集合", name)
		}
	}
}

// ⑨ Cumulative window: the per-exploration total must stay 0 across a whole batch
// of healthy runs, which is the number R296 actually read out of the log.
func TestF249CumulativeWindowStaysZeroAcrossHealthyRuns(t *testing.T) {
	l := f248NewF239Ledger(t)
	for i := 0; i < 5; i++ {
		tally := &f239Tally{}
		tally.observeToolUse("record_fact")
		tally.observeToolResult("record_fact", false, "fact recorded: 1")
		tally.observeToolResult("Bash", true, "ssh: connection refused")
		tally.observeToolResult("Write", true, "tool execution interrupted")
		l.observeRun(f239Run{expID: 7, intentID: int64(i), reason: harness.ReasonCompleted}, tally)
	}
	w, ok := l.snapshot(7)
	if !ok {
		t.Fatal("窗口必须存在")
	}
	if w.otherRejected != 0 {
		t.Fatalf("5 个健康 run 后累计 other_writeback_errors 必须为 0，实际 %d", w.otherRejected)
	}
	if w.runs != 5 {
		t.Fatalf("runs 必须仍为 5（分母不受影响），实际 %d", w.runs)
	}
}
