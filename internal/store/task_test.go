package store

import (
	"errors"
	"testing"
)

func taskSetup(t *testing.T) (*Store, User, Resource, Agent, Agent) {
	t.Helper()
	d, u, r := testDatabase(t)
	ctx := t.Context()
	folder, err := d.CreateFolder(ctx, u.ID, "", "tasks")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.MoveResource(ctx, u.ID, r.ID, folder.ID); err != nil {
		t.Fatal(err)
	}
	agent := func(scope string) Agent {
		_, access := projectGrant(t, d, u, folder.ID, scope)
		a, err := access.Agent("")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	return d, u, r, agent("read write append"), agent("read append")
}

func TestTaskDiscovery(t *testing.T) {
	d, u, r, a, b := taskSetup(t)
	ctx := t.Context()
	check := func(w Agent, n int) {
		t.Helper()
		tasks, err := d.DiscoverTasks(ctx, u.ID, w)
		if err != nil || len(tasks) != n {
			t.Fatal(tasks, err)
		}
	}
	check(b, 0)
	if _, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, b); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	task, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, a)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, a)
	if err != nil || retry != task || task.State != "ready" {
		t.Fatal(retry, err)
	}
	check(b, 1)
	if _, err = d.DiscoverTasks(ctx, u.ID, testAgent(t, d, u, "read append")); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err = d.MoveResource(ctx, u.ID, r.ID, ""); err != nil {
		t.Fatal(err)
	}
	check(b, 0)
	if err = d.MoveResource(ctx, u.ID, r.ID, a.access.FolderID); err != nil {
		t.Fatal(err)
	}
	check(b, 0)
}
