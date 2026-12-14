package server

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

func wsLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink needs privilege on windows (%v); junction form is covered by EvalSymlinks", err)
		}
		t.Fatal(err)
	}
}

// A link planted in the workspace must not widen the root: the reported escape
// (link -> /etc, junction -> C:\\) made read/download/write/delete operate outside.
func TestWorkspaceResolveRefusesLinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("jwt key"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &Server{m: &Manager{dir: root}}
	wsLink(t, outside, filepath.Join(root, "link"))
	if got, ok := s.wsResolve("link/secret.txt"); ok {
		t.Fatalf("escape allowed: %q", got)
	}
	if got, ok := s.wsResolve("link"); ok {
		t.Fatalf("link itself must not resolve into the root: %q", got)
	}
	// The link entry stays nameable lexically (delete must act on the entry) while
	// its resolved form is refused.
	if _, ok := s.wsLexical("link"); !ok {
		t.Fatal("the link entry must stay nameable for deletion")
	}
	if fi, err := os.Lstat(filepath.Join(root, "link")); err != nil || !isLinkEntry(fi.Mode()) {
		t.Fatalf("link must be recognised as a link entry: %v %v", fi, err)
	}
	// Normal paths keep working.
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.wsResolve("sub/new.txt"); !ok || got != filepath.Join(root, "sub", "new.txt") {
		t.Fatalf("normal path broke: %q %v", got, ok)
	}
	if abs, ok := s.wsResolve("../etc/passwd"); !ok || !strings.HasPrefix(abs, root+string(os.PathSeparator)) {
		t.Fatalf("traversal must stay clamped inside the root: %q %v", abs, ok)
	}
}

// The root itself may be a link; a resolved path must still be recognised as being
// inside it (otherwise every request through a linked root fails closed forever).
func TestWorkspaceResolveFollowsLinkedRoot(t *testing.T) {
	real := t.TempDir()
	linkRoot := filepath.Join(t.TempDir(), "root-link")
	wsLink(t, real, linkRoot)
	s := &Server{m: &Manager{dir: linkRoot}}
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, ok := s.wsResolve("sub/a.txt")
	if !ok {
		t.Fatal("linked root must resolve")
	}
	if want := filepath.Join(real, "sub", "a.txt"); got != want {
		t.Fatalf("resolved through link mismatch: got %q want %q", got, want)
	}
}

// Unknown attribution (chat: RunInfo{SessionID} only) must not be able to WRITE
// evidence — that is the reachable escalation the old `if ri.TaskID > 0` guard let
// through. Reads stay permissive for that case (the seeded retester conversation
// reads bindings and cannot carry a TaskID).
func TestFindingTrafficAccessRefusesUnknownAttributionWrites(t *testing.T) {
	s, f, _ := trafficEvidenceServer(t)
	chatCtx := agent.WithRunInfo(t.Context(), agent.RunInfo{SessionID: "conv-1"})
	if err := s.agentFindingTrafficAccess(chatCtx, f.FindingID, true); err == nil {
		t.Fatal("write with unknown attribution must be refused")
	}
	if err := s.agentFindingTrafficAccess(agent.WithRunInfo(t.Context(), agent.RunInfo{TaskID: 0}), f.FindingID, true); err == nil {
		t.Fatal("write with no task id must be refused")
	}
	if err := s.agentFindingTrafficAccess(chatCtx, f.FindingID, false); err != nil {
		t.Fatalf("read must stay allowed for the retester conversation: %v", err)
	}
	// The owning task still passes both ways.
	owning, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || owning == nil || owning.TaskID == nil {
		t.Fatalf("fixture finding has no task: %v", err)
	}
	ownCtx := agent.WithRunInfo(t.Context(), agent.RunInfo{TaskID: *owning.TaskID})
	if err := s.agentFindingTrafficAccess(ownCtx, f.FindingID, true); err != nil {
		t.Fatalf("owning task refused: %v", err)
	}
	// A foreign task must not read or write it.
	other, err := s.m.CreateTask("b4 foreign task", "guard fixture", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	foreignID, _ := strconv.ParseInt(other.ID, 10, 64)
	defer s.m.pg.DeleteTask(foreignID)
	foreignCtx := agent.WithRunInfo(t.Context(), agent.RunInfo{TaskID: foreignID})
	if err := s.agentFindingTrafficAccess(foreignCtx, f.FindingID, false); err == nil {
		t.Fatal("foreign task must not read another task's finding")
	}
}

// A built-in agent's trigger must not be rewritable through the id-only route.
func TestTriggerMutationRefusesBuiltinOwner(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	s := &Server{m: m}
	tr, err := m.pg.CreateTrigger(&db.AgentTrigger{AgentKey: "worker", Enabled: true, IntervalSec: 60, IntervalMessage: "guard fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.pg.DeleteTrigger(tr.ID)
	owner, found, err := s.triggerOwnerAgent(m.pg, tr.ID)
	if err != nil || !found || owner == nil || !owner.Builtin {
		t.Fatalf("worker must be builtin: found=%v owner=%+v err=%v", found, owner, err)
	}
	// F124 D: guardTriggerMutation 现在返回单个 ok —— 被拒绝时它自己写响应
	// （404 未知 id / 400 内置 agent / 5xx 查询失败），调用方直接 return。
	if s.guardTriggerMutation(httptest.NewRecorder(), m.pg, tr.ID) {
		t.Fatal("builtin trigger mutation allowed")
	}
	// A trigger whose agent row is gone stays deletable (inert data, not defaults).
	orphan, err := m.pg.CreateTrigger(&db.AgentTrigger{AgentKey: "ghost_b4_orphan", Enabled: false, IntervalSec: 60})
	if err != nil {
		t.Fatal(err)
	}
	defer m.pg.DeleteTrigger(orphan.ID)
	if !s.guardTriggerMutation(httptest.NewRecorder(), m.pg, orphan.ID) {
		t.Fatal("orphan trigger must stay mutable")
	}

	// F124 D: 未知 id 必须走 404，且响应只写一次（此前是 200 幻影成功 / 双写正文）。
	recUnknown := httptest.NewRecorder()
	if s.guardTriggerMutation(recUnknown, m.pg, 999999999) {
		t.Fatal("unknown trigger id must be refused")
	}
	if recUnknown.Code != 404 {
		t.Fatalf("unknown trigger id: want 404, got %d body=%s", recUnknown.Code, recUnknown.Body.String())
	}
	if n := strings.Count(recUnknown.Body.String(), `"error"`); n != 1 {
		t.Fatalf("响应被写了 %d 次（应为 1 次）: %s", n, recUnknown.Body.String())
	}
}
