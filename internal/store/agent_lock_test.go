package store

import (
	"context"
	"testing"
	"time"
)

func TestAckWaitsForGrantBeforeLockingProjectResource(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	folder, err := d.CreateFolder(ctx, u.ID, "", "project")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.MoveResource(ctx, u.ID, r.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	_, access := projectGrant(t, d, u, folder.ID, "read append")
	a, err := access.Agent("")
	if err != nil {
		t.Fatal(err)
	}
	page, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 64, false)
	if err != nil {
		t.Fatal(err)
	}

	// Pause a project operation between the grant check and the resource lock.
	tx, err := d.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := checkProjectTx(access.ProjectContext(ctx), tx, u.ID, "", OAuthScopeAppend); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.AckAgentPage(ctx, u.ID, r.ID, a, page.Ack)
		done <- err
		close(done)
	}()
	defer func() { cancel(); <-done }()
	for {
		var waiting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks
 WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("ACK did not wait for grant: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := tx.Exec(ctx, "SELECT id FROM resources WHERE id=$1 FOR UPDATE NOWAIT", r.ID); err != nil {
		t.Fatalf("ACK held resource while waiting for grant: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
