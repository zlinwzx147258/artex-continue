package server

import (
	"context"
	"encoding/json"
	"log"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/norma/skill"
	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// maxLedgerSkillName caps the skill name stored for a MISS — that string comes
// straight from the model and is otherwise unbounded.
const maxLedgerSkillName = 128

// ledgerWriteTimeout bounds the metering INSERT. The ledger is a diagnostic side
// channel, but it used to sit synchronously in front of every Skill() call on an
// unbounded d.Exec: with a saturated pool or a stalled postgres the row (and the
// whole tool call, plus its run's cancellation) waited indefinitely. Cutting the
// insert off after this keeps "best-effort metering" true — the tool call still
// runs, only the row is lost (and logged).
const ledgerWriteTimeout = 2 * time.Second

// meteredSkill wraps the Skill meta-tool to append one skill_usage row per call.
// The metering lives here rather than in Registry.OnInvoke because OnInvoke only
// receives the resolved Skill: it never fires for an unknown skill name (norma
// returns a tool error before the hook) and it cannot see the caller's args. Both
// matter — a miss tells you which procedure the agents wished existed.
type meteredSkill struct {
	actool.CoreTool
	pg       *db.DB
	reg      *skill.Registry
	agentKey string
	ri       agent.RunInfo
}

// meterSkillTool returns t unchanged when there is no DB to meter into.
func meterSkillTool(t actool.CoreTool, pg *db.DB, reg *skill.Registry, agentKey string, ri agent.RunInfo) actool.CoreTool {
	if pg == nil {
		return t
	}
	return &meteredSkill{CoreTool: t, pg: pg, reg: reg, agentKey: agentKey, ri: ri}
}

func (m *meteredSkill) Call(ctx context.Context, input json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	m.record(ctx, input)
	return m.CoreTool.Call(ctx, input, tc)
}

// record appends the ledger row. Best-effort by design: a metering failure must
// never turn into a failed skill invocation, so every error path just logs — but
// it must also never *block* the invocation, hence the caller's ctx plus the
// ledgerWriteTimeout above (ctx cancellation alone would not free a connection
// wedged inside the driver).
func (m *meteredSkill) record(ctx context.Context, input json.RawMessage) {
	var in struct {
		Name string `json:"name"`
		Args string `json:"args"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return // malformed call; norma will reject it too
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return
	}
	// Resolve to the directory name so the ledger keys match agent_skill_visibility
	// and the skills page (a skill's display Name can differ from its directory).
	found := false
	if m.reg != nil {
		if s, ok := m.reg.Get(name); ok {
			found = true
			if s.Dir != "" {
				name = filepath.Base(s.Dir)
			}
		}
	}
	// Rune-safe cap: the name is model-supplied and often Chinese/accented, and
	// cutting at a byte offset can split a character. skill is TEXT and postgres
	// rejects invalid UTF-8, so a mid-character cut would turn a logged miss into a
	// dropped row (or a driver error) — the regression test for this is
	// TestLedgerSkillNameRuneSafe.
	name = capLedgerSkillName(name)
	// A cancelled parent ctx must not silently skip the row: with the parent ctx the
	// INSERT would be cancelled by the very run it is accounting for. Reset to the
	// first ctx value if it is not usable, then apply the timeout.
	base := ctx
	if base == nil || base.Err() != nil {
		base = context.Background()
	}
	wctx, cancel := context.WithTimeout(base, ledgerWriteTimeout)
	defer cancel()
	if err := m.pg.InsertSkillUsageContext(wctx, &db.SkillUsage{
		Skill:         name,
		AgentKey:      m.agentKey,
		TaskID:        m.ri.TaskID,
		ExplorationID: m.ri.ExplorationID,
		IntentID:      m.ri.IntentID,
		SessionID:     m.ri.SessionID,
		ArgsLen:       len(in.Args),
		Found:         found,
	}); err != nil {
		log.Printf("[skillusage] insert: %v", err)
	}
}

// capLedgerSkillName bounds a model-supplied skill name to maxLedgerSkillName
// *runes*, never splitting a multi-byte character. A byte-wise cut used to emit
// invalid UTF-8, which postgres rejects for a TEXT column — so the ledger row was
// lost exactly when the model asked for a Chinese-named skill.
func capLedgerSkillName(name string) string {
	if !utf8.ValidString(name) {
		name = strings.ToValidUTF8(name, "\uFFFD")
	}
	runes := []rune(name)
	if len(runes) > maxLedgerSkillName {
		return string(runes[:maxLedgerSkillName])
	}
	return name
}
