package db

import (
	"context"
	"time"
)

// DBLog is one persisted backend log row from the server_logs table.
type DBLog struct {
	ID        int64
	CreatedAt time.Time
	Level     string
	Tag       string
	Text      string
}

// InsertLog appends one log line and returns its auto-assigned id.
//
// level/tag/text are cleaned before the INSERT. The log sink feeds this from
// arbitrary fmt/log output — tool stdout, captured HTTP bodies, error strings
// built from raw bytes — so text routinely carries NUL or truncated UTF-8. With
// client_encoding=UTF8, one such byte failed the INSERT with SQLSTATE 22021 and
// the line was dropped (the async writer only reports it to stderr), which is
// how the largest block of production failures arose. Cleaning here keeps the
// row; the alternative — rejecting it — loses the log entry entirely.
func (d *DB) InsertLog(level, tag, text string) (int64, error) {
	var id int64
	err := d.QueryRowContext(context.Background(),
		"INSERT INTO server_logs(level,tag,text) VALUES($1,$2,$3) RETURNING id",
		utf8Clean(level), utf8Clean(tag), utf8Clean(text),
	).Scan(&id)
	return id, err
}

// clampLogLimit keeps a negative page size away from PostgreSQL. The HTTP layer
// (server.getLogsHistory) only clamps the *upper* bound, so ?limit=-1 was passed
// through verbatim and made the whole request fail with "LIMIT must not be
// negative" instead of returning an empty page.
func clampLogLimit(limit int) int {
	if limit < 0 {
		return 0
	}
	return limit
}

// RecentLogs returns the most recent limit rows, oldest-first.
func (d *DB) RecentLogs(limit int) ([]*DBLog, error) {
	rows, err := d.QueryContext(context.Background(),
		`SELECT id, created_at, level, tag, text
		   FROM server_logs
		  ORDER BY id DESC
		  LIMIT $1`, clampLogLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DBLog
	for rows.Next() {
		l := &DBLog{}
		if err := rows.Scan(&l.ID, &l.CreatedAt, &l.Level, &l.Tag, &l.Text); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	// A dropped connection or a cancelled statement makes Next() return false with
	// an error; without this check the caller would get a silently truncated page
	// and a nil error.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to oldest-first
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListLogsBefore returns up to limit rows with id < beforeID, oldest-first.
func (d *DB) ListLogsBefore(beforeID int64, limit int) ([]*DBLog, error) {
	rows, err := d.QueryContext(context.Background(),
		`SELECT id, created_at, level, tag, text
		   FROM server_logs
		  WHERE id < $1
		  ORDER BY id DESC
		  LIMIT $2`, beforeID, clampLogLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*DBLog
	for rows.Next() {
		l := &DBLog{}
		if err := rows.Scan(&l.ID, &l.CreatedAt, &l.Level, &l.Tag, &l.Text); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	// Same silent-truncation guard as RecentLogs.
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to oldest-first
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// PruneServerLogs deletes aged server_logs rows in bounded batches to prevent
// unbounded 24h table growth (F402 / B-42).
func (d *DB) PruneServerLogs(ctx context.Context, olderThan time.Duration, batchLimit int) (int64, error) {
	if olderThan <= 0 || batchLimit <= 0 {
		return 0, nil
	}
	res, err := d.ExecContext(ctx, `
DELETE FROM server_logs
WHERE id IN (
    SELECT id FROM server_logs
    WHERE created_at < now() - make_interval(secs => $1)
    ORDER BY id
    LIMIT $2
)`, int64(olderThan.Seconds()), batchLimit)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}
