package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrTaskConflict = errors.New("task changed or lease unavailable")

type Task struct {
	ID       string     `json:"task_id"`
	Resource string     `json:"resource"`
	Version  int        `json:"base_version"`
	Revision int64      `json:"revision"`
	State    string     `json:"state"`
	Deadline *time.Time `json:"deadline,omitempty"`
}

const taskFields = `task_id::text,resource_id::text,base_version,revision,
 CASE WHEN done THEN 'done' WHEN deadline>clock_timestamp() THEN 'leased' ELSE 'ready' END,deadline`

func scanTask(row pgx.Row) (Task, error) {
	var task Task
	err := row.Scan(&task.ID, &task.Resource, &task.Version, &task.Revision, &task.State, &task.Deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrTaskConflict
	}
	return task, err
}

func (a Agent) taskAccess(ctx context.Context, tx pgx.Tx, owner, id, scope string) error {
	if a.access.FolderID == "" || !validUUIDs(owner) || owner == AnonymousUserID || id != "" && !validUUIDs(id) {
		return ErrNotFound
	}
	if err := checkProjectTx(a.access.ProjectContext(ctx), tx, owner, id, scope); err != nil {
		return err
	}
	if scope == OAuthScopeAppend {
		return a.check(ctx, tx, owner, OAuthScopeRead)
	}
	return nil
}

// Publishing the same version never resets an existing lease. The document
// holds the brief, so queue size is bounded by the account's resource quota.
func (d *Store) PublishTask(ctx context.Context, owner, id string, version int, a Agent) (Task, error) {
	var out Task
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if id == "" {
			return ErrNotFound
		}
		if err := a.taskAccess(ctx, tx, owner, id, OAuthScopeWrite); err != nil {
			return err
		}
		h, err := lockContentTx(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		if h.TakenDown || h.QuickShare || h.Sealed || h.Key == "" || h.Encoding != defaultTextEncoding || !TextLike(h.Type) {
			return ErrNotAppendable
		}
		if h.Version != version {
			return ErrTaskConflict
		}
		_, err = tx.Exec(ctx, `INSERT INTO agent_tasks(resource_id,project_id,base_version) VALUES($1,$2,$3)
 ON CONFLICT(resource_id) DO UPDATE SET task_id=excluded.task_id,project_id=excluded.project_id,base_version=excluded.base_version,
 revision=1,created_at=excluded.created_at,holder=NULL,instance=NULL,deadline=NULL,last_action=NULL,last_request=NULL,done=false
 WHERE agent_tasks.base_version<>excluded.base_version`, id, a.access.FolderID, version)
		if err != nil {
			return err
		}
		out, err = scanTask(tx.QueryRow(ctx, "SELECT "+taskFields+" FROM agent_tasks WHERE resource_id=$1 AND project_id=$2", id, a.access.FolderID))
		return err
	})
	return out, err
}

// Poll a bounded batch. Active leases never displace claimable work.
func (d *Store) DiscoverTasks(ctx context.Context, owner string, a Agent) ([]Task, error) {
	var tasks []Task
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		if err := a.taskAccess(ctx, tx, owner, "", OAuthScopeRead); err != nil {
			return err
		}
		args := []any{owner, a.access.FolderID}
		clause := projectClause(a.access.ProjectContext(ctx), &args)
		rows, err := tx.Query(ctx, `SELECT `+taskFields+` FROM agent_tasks t JOIN resources r ON r.id=t.resource_id
 WHERE r.owner_id=$1 AND t.project_id=$2 AND NOT done AND (deadline IS NULL OR deadline<=statement_timestamp())
 AND r.version=t.base_version AND r.deleted_at IS NULL AND r.taken_down_at IS NULL AND r.sealed_key IS NULL AND r.expires_at IS NULL`+clause+`
 ORDER BY t.created_at,t.resource_id LIMIT 32`, args...)
		if err != nil {
			return err
		}
		tasks, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Task])
		return err
	})
	return tasks, err
}
