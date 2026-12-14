package db

import (
	"context"
	"time"
)

// ToolUsage is one catalog tool invocation. It stores attribution dimensions only:
// tool arguments and results are deliberately excluded from the ledger.
type ToolUsage struct {
	ToolKey       string `json:"tool_key"`
	AgentKey      string `json:"agent_key"`
	TaskID        int64  `json:"task_id"`
	ExplorationID int64  `json:"exploration_id"`
	IntentID      int64  `json:"intent_id"`
	SessionID     string `json:"session_id"`
}

// toolUsageInsertTimeout bounds the best-effort metering write.
//
// The call sits on the tool-call hot path (server.meteredTool wraps every catalog
// tool), so it must never outlast the call it measures. Without a deadline the
// embedded *sql.DB Exec ran on context.Background(): one slow query or an
// exhausted pool blocked the tool indefinitely, and cancelling the run (user stop
// / task timeout) could not interrupt it either. Metering is best-effort, so
// giving up after this long is strictly better than stalling the agent.
const toolUsageInsertTimeout = 2 * time.Second

// InsertToolUsage appends one ledger row. Runtime callers treat metering as
// best-effort so a statistics failure never interrupts the tool itself.
//
// F275: when PostgreSQL is unreachable the row goes to the local spool instead of
// being lost. R339 measured 4 lost tool_usage inserts during a 52-minute outage —
// small per row, but the ledger's whole purpose is being complete.
func (d *DB) InsertToolUsage(u *ToolUsage) error {
	ctx, cancel := context.WithTimeout(context.Background(), toolUsageInsertTimeout)
	defer cancel()
	_, err := d.ExecContext(ctx, `
INSERT INTO tool_usage(tool_key, agent_key, task_id, exploration_id, intent_id, session_id)
VALUES ($1, NULLIF($2,''), $3, $4, $5, NULLIF($6,''))`,
		u.ToolKey, u.AgentKey, nullIfZero(u.TaskID), nullIfZero(u.ExplorationID),
		nullIfZero(u.IntentID), u.SessionID)
	if err != nil && IsUnavailable(err) {
		if handled, _ := d.deferWrite(spoolTypToolUsage, spoolKey(spoolTypToolUsage), u); handled {
			return nil // 已转存 spool，PG 恢复后重放
		}
	}
	return err
}

// ToolUsageCounts returns invocation totals keyed by catalog tool key. Entries
// without calls are absent; API callers merge the result into the tools catalog.
func (d *DB) ToolUsageCounts() (map[string]int, error) {
	rows, err := d.Query(`
SELECT tool_key, COUNT(*)
FROM tool_usage
GROUP BY tool_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var key string
		var calls int
		if err := rows.Scan(&key, &calls); err != nil {
			return nil, err
		}
		out[key] = calls
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	archived, err := d.archivedTaskAggregates()
	if err != nil {
		return nil, err
	}
	for _, aggregate := range archived {
		for key, calls := range aggregate.Tools {
			out[key] += calls
		}
	}
	return out, nil
}
