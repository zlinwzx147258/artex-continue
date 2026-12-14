package server

import (
	"context"
	"encoding/json"
	"iter"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

const triggerProbeAgent = "attr_probe_agent"

// attributionProbe records what a REAL trigger-driven conversation sees from inside
// a tool call: the run's RunInfo and the verdict of the finding-evidence access
// guard evaluated on that same ctx. Both are read from the live tool-call context,
// so the assertions cover the whole chain the fix touches (trigger queue ->
// runConversationSync -> ChatAgent.Chat -> tool call) instead of a hand-built ctx.
type attributionProbe struct {
	mu    sync.Mutex
	infos []agent.RunInfo
	errs  []error
}

func (p *attributionProbe) record(ri agent.RunInfo, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.infos = append(p.infos, ri)
	p.errs = append(p.errs, err)
}

func (p *attributionProbe) snapshot() ([]agent.RunInfo, []error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]agent.RunInfo(nil), p.infos...), append([]error(nil), p.errs...)
}

func (p *attributionProbe) wait(t *testing.T, want int) ([]agent.RunInfo, []error) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if infos, errs := p.snapshot(); len(infos) >= want {
			return infos, errs
		}
		time.Sleep(10 * time.Millisecond)
	}
	infos, errs := p.snapshot()
	t.Fatalf("probe tool calls: got %d want %d (errs=%v)", len(infos), want, errs)
	return nil, nil
}

// attributionProvider drives one probe tool call on the first round, then a plain
// reply. The tool is only called when the harness really advertised it.
type attributionProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *attributionProvider) round() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return p.calls
}

func (p *attributionProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.round()
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("done")}}, "end_turn", llm.Usage{}, nil
}

func (p *attributionProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		if p.round() == 1 {
			for _, ts := range req.Tools {
				if ts.Name != "attr_probe" {
					continue
				}
				if !yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "attr-1", ToolName: "attr_probe"}, nil) {
					return
				}
				if !yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{}`}, nil) {
					return
				}
				if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, nil) {
					return
				}
				if !yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil) {
					return
				}
				return
			}
		}
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "done"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

// triggerAttributionServer reuses the evidence fixture, but revives its run context:
// that fixture cancels s.ctx to stop the background workers, and pumpLocked refuses
// to launch any queued fire while s.ctx is done, so the trigger queue would never
// run. The probe tool then executes inside a genuine chat turn.
func triggerAttributionServer(t *testing.T) (*Server, *db.RecordedFinding, *attributionProbe) {
	t.Helper()
	s, f, _ := trafficEvidenceServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	s.ctx = ctx
	t.Cleanup(cancel)

	probe := &attributionProbe{}
	oldAugment := agent.ToolAugment
	t.Cleanup(func() { agent.ToolAugment = oldAugment })
	agent.ToolAugment = func(_ context.Context, agentKey string) ([]actool.CoreTool, agent.DeferredInfo, func()) {
		if agentKey != triggerProbeAgent {
			return nil, agent.DeferredInfo{}, func() {}
		}
		return []actool.CoreTool{actool.Build(actool.Spec{
			Name:   "attr_probe",
			Schema: map[string]any{"type": "object", "properties": map[string]any{}},
			Run: func(ctx context.Context, _ json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
				// Exactly what toolBindFindingTraffic asks: the run's ctx, a write.
				probe.record(agent.RunInfoFrom(ctx), s.agentFindingTrafficAccess(ctx, f.FindingID, true))
				return actool.Text("probed"), nil
			},
		})}, agent.DeferredInfo{}, func() {}
	}
	s.chatAgent = agent.NewChatAgent(&attributionProvider{}, "fixture", s.m.dir, nil, 100000)
	s.chatAgent.SetNonStreaming(func() bool { return false })
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM conversation_activities WHERE conversation_id IN (SELECT id FROM conversations WHERE agent_key=$1)`, triggerProbeAgent)
		_, _ = s.m.pg.Exec(`DELETE FROM conversations WHERE agent_key=$1`, triggerProbeAgent)
	})
	return s, f, probe
}

// A finding/goal trigger fire is task-scoped, so the task it was raised for must
// reach the run's ctx: agent/chat.go attaches only the session id, which left the
// run with unknown attribution and made the fail-closed evidence guard refuse a
// genuinely task-owned flow (the shipped regression).
func TestTriggerRunAttributesFindingEvidenceWrite(t *testing.T) {
	s, f, probe := triggerAttributionServer(t)
	finding, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || finding == nil || finding.TaskID == nil {
		t.Fatalf("fixture finding has no owning task: %v %+v", err, finding)
	}
	taskID := *finding.TaskID
	s.StartTriggeredRun(triggerProbeAgent, "finding 触发", "bind the evidence", taskID, true, "desc", "goal")
	infos, errs := probe.wait(t, 1)
	if infos[0].TaskID != taskID {
		t.Fatalf("trigger run attribution = %+v, want TaskID=%d", infos[0], taskID)
	}
	if infos[0].SessionID == "" {
		t.Fatalf("trigger run lost the chat session id: %+v", infos[0])
	}
	if errs[0] != nil {
		t.Fatalf("owning task's trigger run was refused the evidence write: %v", errs[0])
	}
}

// A taskless fire (interval trigger) belongs to no task, so nothing may be
// attributed to it: the guard must keep refusing the write. This is what stops the
// fix from reopening the escalation it was hardening.
func TestTasklessTriggerRunRefusesEvidenceWrite(t *testing.T) {
	s, _, probe := triggerAttributionServer(t)
	s.StartTriggeredRun(triggerProbeAgent, "定时触发", "bind nothing", 0, false, "", "")
	infos, errs := probe.wait(t, 1)
	if infos[0].TaskID != 0 {
		t.Fatalf("taskless trigger run gained attribution: %+v", infos[0])
	}
	if errs[0] == nil {
		t.Fatal("taskless trigger run must not write finding evidence")
	}
}

// Attribution alone is not authorisation: a run carrying a task that does not own
// the finding, or a task that merely inherits it, must still be refused (the write
// counterpart of B4's foreign-task read assertion).
func TestFindingTrafficAccessRefusesForeignAndInheritedWrites(t *testing.T) {
	s, f, _ := trafficEvidenceServer(t)
	finding, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || finding == nil || finding.TaskID == nil {
		t.Fatalf("fixture finding has no owning task: %v %+v", err, finding)
	}
	owning := *finding.TaskID

	foreign, err := s.m.CreateTask("attr foreign task", "guard fixture", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	foreignID, _ := strconv.ParseInt(foreign.ID, 10, 64)
	t.Cleanup(func() { s.m.pg.DeleteTask(foreignID) })
	if err := s.agentFindingTrafficAccess(agent.WithRunInfo(t.Context(), agent.RunInfo{TaskID: foreignID}), f.FindingID, true); err == nil {
		t.Fatal("foreign task must not WRITE another task's evidence")
	}

	child, err := s.m.CreateTaskWithOptions("attr inherited task", "guard fixture", db.TaskCreateOptions{SourceTaskIDs: []int64{owning}})
	if err != nil {
		t.Fatal(err)
	}
	childID, _ := strconv.ParseInt(child.ID, 10, 64)
	t.Cleanup(func() { s.m.pg.DeleteTask(childID) })
	if err := s.agentFindingTrafficAccess(agent.WithRunInfo(t.Context(), agent.RunInfo{TaskID: childID}), f.FindingID, true); err == nil {
		t.Fatal("inherited finding evidence must stay read-only")
	}

	// A stamp naming a task the registry does not know is not an owner either.
	if err := s.agentFindingTrafficAccess(agent.WithRunInfo(t.Context(), agent.RunInfo{TaskID: 999999999}), f.FindingID, true); err == nil {
		t.Fatal("unknown task must not write evidence")
	}
}
