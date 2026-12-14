package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

const MaxTaskCategoryNameRunes = 80

// MaxTaskCategoryBatchSize bounds one batch move so a single request cannot lock
// an unbounded number of task rows.
const MaxTaskCategoryBatchSize = 100

var (
	ErrTaskCategoryInvalid      = errors.New("invalid task category")
	ErrTaskCategoryNameConflict = errors.New("task category name already exists")
	ErrTaskCategoryNotFound     = errors.New("task category not found")
	ErrTaskCategoryTaskNotFound = errors.New("task not found")
)

// TaskCategory is a globally reusable task grouping label.
type TaskCategory struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	NKey      string    `json:"-"`
	TaskCount int       `json:"task_count"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const taskCategoryCols = `category.id, category.name, category.nkey,
       count(task.id) FILTER (WHERE task.deleted_at IS NULL),
       category.created_at, category.updated_at`

func scanTaskCategory(row interface{ Scan(...any) error }) (TaskCategory, error) {
	var category TaskCategory
	err := row.Scan(&category.ID, &category.Name, &category.NKey, &category.TaskCount, &category.CreatedAt, &category.UpdatedAt)
	return category, err
}

func normalizeTaskCategoryName(name string) (string, string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return "", "", fmt.Errorf("%w: name is required", ErrTaskCategoryInvalid)
	}
	if utf8.RuneCountInString(name) > MaxTaskCategoryNameRunes {
		return "", "", fmt.Errorf("%w: name exceeds %d characters", ErrTaskCategoryInvalid, MaxTaskCategoryNameRunes)
	}
	return name, strings.ToLower(name), nil
}

func taskCategoryUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// taskCategoryDeadlockRetryDelays bounds the 40P01 retries for the category
// write paths. The ordering rules on those paths (category row before task
// rows, task rows in ascending id) remove the cycles that a fixed lock order can
// remove, but a batch move into category X only orders *its own* task rows: a
// concurrent delete of a different category Y can still touch the same rows, and
// the order in which a plan visits the rows of an UPDATE is not something the
// statement can pin down. PostgreSQL documents deadlock as a normal concurrent
// outcome that the application is expected to retry, so the rare remainder is
// retried here rather than passed to the caller.
//
// The three operations are idempotent (set/clear a category, delete a category),
// and each attempt starts a fresh transaction, so replaying one is safe. Retries
// are deliberately few and short: they must not hide a genuine ordering bug, and
// on exhaustion the original 40P01 is returned unchanged.
var taskCategoryDeadlockRetryDelays = [...]time.Duration{
	2 * time.Millisecond,
	10 * time.Millisecond,
	50 * time.Millisecond,
}

// taskCategoryLockTimeoutRetryDelays is the 55P03 schedule for the same paths.
//
// F125/R67: these writers are exactly the ones a lock_timeout expiry reaches in
// production. The cluster runs `lock_timeout = 15s` server-side (inherited by the
// production database, not just the test one), these transactions take explicit
// FOR UPDATE / FOR NO KEY UPDATE locks on the category row before touching task
// rows, and R67 measured the resulting 55P03 escaping to the caller in the R17
// harness. A lock-timeout expiry on an idempotent set/clear/delete is transient
// contention — the holder still owns the lock but will give it up — so unlike a
// business error it is worth replaying.
//
// The schedule is longer than the deadlock one and is reused from db/retry.go
// (lockTimeoutRetryDelays) so the runtime 55P03 policy exists in one place: a
// deadlock victim is already rolled back, but a lock-timeout loser is waiting on
// a transaction that is still running, so the retry has to give the holder time.
// Bounded at 3 retries / 525ms, after which the original 55P03 reaches the
// caller unchanged.
//
// The guard against retrying a *permanent* 55P03 is at the call sites, not here:
// an uncategorized move (categoryID == nil) is a bare UPDATE tasks with no
// explicit lock statement, so it cannot raise the 55P03 this exists to absorb
// and still runs through the shared loop unchanged.
var taskCategoryLockTimeoutRetryDelays = lockTimeoutRetryDelays[:]

// withTaskCategoryDeadlockRetry replays fn for 40P01 *and* 55P03, never for
// other errors, and never swallows the final failure. The loop itself lives in
// db/retry.go (withContentionRetry); this keeps only its own delay budgets, so
// the retry policy exists in one place instead of several copies that could
// drift. Each class is bounded on its own schedule.
func withTaskCategoryDeadlockRetry(fn func() error) error {
	return withLockTimeoutRetry(taskCategoryDeadlockRetryDelays[:], taskCategoryLockTimeoutRetryDelays, time.Sleep, fn)
}

func (d *DB) CreateTaskCategory(name string) (*TaskCategory, error) {
	name, nkey, err := normalizeTaskCategoryName(name)
	if err != nil {
		return nil, err
	}
	category, err := scanTaskCategory(d.QueryRow(`
WITH inserted AS (
    INSERT INTO task_categories(name, nkey)
    VALUES ($1,$2)
    ON CONFLICT (nkey) DO NOTHING
    RETURNING *
)
SELECT inserted.id, inserted.name, inserted.nkey, 0, inserted.created_at, inserted.updated_at
FROM inserted`, name, nkey))
	if err == sql.ErrNoRows {
		return nil, ErrTaskCategoryNameConflict
	}
	if err != nil {
		return nil, err
	}
	return &category, nil
}

func (d *DB) ListTaskCategories() ([]*TaskCategory, error) {
	rows, err := d.Query(`
SELECT ` + taskCategoryCols + `
FROM task_categories category
LEFT JOIN tasks task ON task.category_id=category.id
GROUP BY category.id
ORDER BY category.name, category.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	categories := []*TaskCategory{}
	for rows.Next() {
		category, err := scanTaskCategory(rows)
		if err != nil {
			return nil, err
		}
		categories = append(categories, &category)
	}
	return categories, rows.Err()
}

func (d *DB) GetTaskCategory(id int64) (*TaskCategory, error) {
	category, err := scanTaskCategory(d.QueryRow(`
SELECT `+taskCategoryCols+`
FROM task_categories category
LEFT JOIN tasks task ON task.category_id=category.id
WHERE category.id=$1
GROUP BY category.id`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &category, nil
}

func (d *DB) RenameTaskCategory(id int64, name string) (*TaskCategory, error) {
	name, nkey, err := normalizeTaskCategoryName(name)
	if err != nil {
		return nil, err
	}
	category, err := scanTaskCategory(d.QueryRow(`
WITH updated AS (
    UPDATE task_categories SET name=$2, nkey=$3 WHERE id=$1 RETURNING *
)
SELECT updated.id, updated.name, updated.nkey,
       (SELECT count(*) FROM tasks WHERE category_id=updated.id AND deleted_at IS NULL),
       updated.created_at, updated.updated_at
FROM updated`, id, name, nkey))
	if err == sql.ErrNoRows {
		return nil, ErrTaskCategoryNotFound
	}
	if taskCategoryUniqueViolation(err) {
		return nil, ErrTaskCategoryNameConflict
	}
	if err != nil {
		return nil, err
	}
	return &category, nil
}

// DeleteTaskCategory removes a category and returns its tasks to the
// uncategorized bucket.
//
// It runs as one transaction that takes the category row exclusively, then
// nulls the referencing task rows in ascending id order. Both steps exist to
// keep the lock *order* identical to SetTaskCategory/SetTasksCategory, which is
// the only property that makes the three paths deadlock-free together:
//
//   - The category row is locked before any tasks row, matching the writers'
//     category-then-tasks order.
//   - The children are cleared in ascending id order instead of being left to
//     the ON DELETE SET NULL cascade. A cascade locks the children in
//     tasks_category_id_fkey order, while a batch move's UPDATE locks them in
//     whatever order the plan produces; two different orders over an overlapping
//     row set is exactly the 40P01 cycle the R17 harness reports. Ordering both
//     sides by id removes the cycle, and it leaves the cascade with no rows left
//     to write.
//
// Rows are matched by category_id with no deleted_at filter because the cascade
// this replaces also cleared soft-deleted rows.
func (d *DB) DeleteTaskCategory(id int64) (bool, error) {
	var deleted bool
	err := withTaskCategoryDeadlockRetry(func() error {
		ok, err := d.deleteTaskCategoryOnce(id)
		deleted = ok
		return err
	})
	if err != nil {
		return false, err
	}
	return deleted, nil
}

func (d *DB) deleteTaskCategoryOnce(id int64) (bool, error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback() //nolint:errcheck

	var locked int64
	switch err := tx.QueryRow(`SELECT id FROM task_categories WHERE id=$1 FOR UPDATE`, id).Scan(&locked); {
	case err == sql.ErrNoRows:
		// Same contract as a DELETE that matched nothing.
		return false, nil
	case err != nil:
		return false, err
	}
	if _, err := tx.Exec(`SELECT id FROM tasks WHERE category_id=$1 ORDER BY id FOR NO KEY UPDATE`, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`UPDATE tasks SET category_id=NULL WHERE category_id=$1`, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM task_categories WHERE id=$1`, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// SetTaskCategory updates one live task. A nil category means uncategorized.
func (d *DB) SetTaskCategory(taskID int64, categoryID *int64) (*TaskCategory, error) {
	var category *TaskCategory
	err := withTaskCategoryDeadlockRetry(func() error {
		moved, err := d.setTaskCategoryOnce(taskID, categoryID)
		category = moved
		return err
	})
	if err != nil {
		return nil, err
	}
	return category, nil
}

func (d *DB) setTaskCategoryOnce(taskID int64, categoryID *int64) (*TaskCategory, error) {
	if categoryID == nil {
		result, err := d.Exec(`UPDATE tasks SET category_id=NULL WHERE id=$1 AND deleted_at IS NULL`, taskID)
		if err != nil {
			return nil, err
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return nil, err
		}
		if rows == 0 {
			return nil, ErrTaskCategoryTaskNotFound
		}
		return nil, nil
	}
	if *categoryID <= 0 {
		return nil, fmt.Errorf("%w: category id must be positive", ErrTaskCategoryInvalid)
	}
	// Explicit transaction with a leading FOR NO KEY UPDATE: the previous
	// single-statement CTE only *read* the category, so under READ COMMITTED a
	// concurrent DeleteTaskCategory could commit after that read and the UPDATE
	// below then hit the tasks_category_id_fkey check with a raw 23503 instead of a
	// clean ErrTaskCategoryNotFound. A data-modifying CTE may also run before the
	// reading CTE is demanded, so the lock must be taken by its own statement to be
	// deterministic.
	//
	// The mode must be FOR NO KEY UPDATE, not FOR SHARE. The lock is taken before
	// the tasks row is touched, so a category-first order is only a real ordering
	// discipline if two writers into the same category cannot both hold it: FOR
	// SHARE instances are mutually compatible, so N writers could each hold the
	// category and then race for the same tasks rows in different orders, which is
	// the 40P01 the R17 harness reports. FOR NO KEY UPDATE is mutually exclusive
	// (writers into one category now serialize) while staying compatible both with
	// the FOR KEY SHARE that a foreign key check takes and with RenameTaskCategory's
	// implicit NO KEY UPDATE, so unrelated work is not blocked. It still conflicts
	// with the DELETE's exclusive lock, which is what keeps 23503 impossible.
	tx, err := d.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	var locked int
	switch err := tx.QueryRow(`SELECT 1 FROM task_categories WHERE id=$1 FOR NO KEY UPDATE`, *categoryID).Scan(&locked); {
	case err == sql.ErrNoRows:
		// Same error precedence as before: a missing task wins over a missing category.
		var taskExists bool
		if checkErr := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, taskID).Scan(&taskExists); checkErr != nil {
			return nil, checkErr
		}
		if !taskExists {
			return nil, ErrTaskCategoryTaskNotFound
		}
		return nil, ErrTaskCategoryNotFound
	case err != nil:
		return nil, err
	}

	result, err := tx.Exec(`UPDATE tasks SET category_id=$1 WHERE id=$2 AND deleted_at IS NULL`, *categoryID, taskID)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n == 0 {
		return nil, ErrTaskCategoryTaskNotFound
	}
	category, err := scanTaskCategory(tx.QueryRow(`
SELECT `+taskCategoryCols+`
FROM task_categories category
LEFT JOIN tasks task ON task.category_id=category.id
WHERE category.id=$1
GROUP BY category.id`, *categoryID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &category, nil
}

// SetTasksCategory moves several tasks into one category (nil = uncategorized)
// inside a single transaction, so a half-applied batch is never observable.
// It returns the ids that were actually updated — ids missing from that slice
// were deleted between selection and submit — plus the refreshed category row
// whose task_count already reflects this move.
func (d *DB) SetTasksCategory(taskIDs []int64, categoryID *int64) ([]int64, *TaskCategory, error) {
	if len(taskIDs) == 0 {
		return nil, nil, fmt.Errorf("%w: task ids are required", ErrTaskCategoryInvalid)
	}
	if len(taskIDs) > MaxTaskCategoryBatchSize {
		return nil, nil, fmt.Errorf("%w: at most %d tasks per request", ErrTaskCategoryInvalid, MaxTaskCategoryBatchSize)
	}
	for _, id := range taskIDs {
		if id <= 0 {
			return nil, nil, fmt.Errorf("%w: task id must be positive", ErrTaskCategoryInvalid)
		}
	}
	if categoryID != nil && *categoryID <= 0 {
		return nil, nil, fmt.Errorf("%w: category id must be positive", ErrTaskCategoryInvalid)
	}
	// Validation and the batch-size bound stay outside the retry so a caller
	// cannot make this loop by passing bad input.
	var updated []int64
	var category *TaskCategory
	err := withTaskCategoryDeadlockRetry(func() error {
		ids, cat, err := d.setTasksCategoryOnce(taskIDs, categoryID)
		updated, category = ids, cat
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return updated, category, nil
}

func (d *DB) setTasksCategoryOnce(taskIDs []int64, categoryID *int64) ([]int64, *TaskCategory, error) {
	tx, err := d.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	// Locking the category row inside the transaction keeps a concurrent delete
	// from turning the UPDATE below into a foreign key violation. A bare EXISTS
	// (or a data-modifying CTE that may be planned after the UPDATE) is not enough
	// under READ COMMITTED: the delete could commit between the read and the
	// UPDATE's FK check.
	//
	// FOR NO KEY UPDATE rather than FOR SHARE is load-bearing, not a preference.
	// The delete path takes its own lock on the category row and then cascades to
	// the tasks rows through ON DELETE SET NULL, i.e. it acquires category-then-task
	// in one statement. This path acquires category-then-task too, so the two agree
	// on the order -- but only if they cannot interleave inside it. FOR SHARE permit
	// several of these transactions to hold the same category row at once, so each
	// one still raced for the tasks rows while every one of them was waiting on the
	// delete's exclusive category lock; PostgreSQL reported exactly that cycle as
	// "Process A waits for ShareLock on transaction ... blocked by B / Process B:
	// DELETE FROM task_categories WHERE id=$1" with CONTEXT "while locking tuple
	// (N,M) in relation tasks". FOR NO KEY UPDATE is mutually exclusive, so writers
	// into one category serialize and the cycle cannot form. It stays compatible
	// with the FOR KEY SHARE an FK check takes and with RenameTaskCategory's
	// implicit NO KEY UPDATE, and still conflicts with the DELETE's lock, so 23503
	// remains impossible.
	if categoryID != nil {
		var locked int
		switch err := tx.QueryRow(`SELECT 1 FROM task_categories WHERE id=$1 FOR NO KEY UPDATE`, *categoryID).Scan(&locked); {
		case err == sql.ErrNoRows:
			return nil, nil, ErrTaskCategoryNotFound
		case err != nil:
			return nil, nil, err
		}
	}
	// The category lock above fixed category row ordering but not task row
	// ordering: two batches into *different* categories can share task ids and
	// still take those rows in different orders, which is the residual cycle the
	// R17 harness catches. Nothing can be put after this UPDATE to order it
	// (PostgreSQL's UPDATE has no ORDER BY), so the task rows are claimed first
	// in ascending id order and the UPDATE then walks the same order.
	if _, err := tx.Exec(`SELECT id FROM tasks WHERE id=ANY($1::bigint[]) ORDER BY id FOR NO KEY UPDATE`, taskIDs); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(`
UPDATE tasks SET category_id=$2
WHERE id=ANY($1::bigint[]) AND deleted_at IS NULL
RETURNING id`, taskIDs, categoryID)
	if err != nil {
		return nil, nil, err
	}
	updated := make([]int64, 0, len(taskIDs))
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, nil, err
		}
		updated = append(updated, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	var category *TaskCategory
	if categoryID != nil {
		fetched, err := scanTaskCategory(tx.QueryRow(`
SELECT `+taskCategoryCols+`
FROM task_categories category
LEFT JOIN tasks task ON task.category_id=category.id
WHERE category.id=$1
GROUP BY category.id`, *categoryID))
		if err != nil {
			return nil, nil, err
		}
		category = &fetched
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return updated, category, nil
}
