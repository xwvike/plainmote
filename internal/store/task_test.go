package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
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

func command(task Task) TaskCommand { return TaskCommand{task.ID, task.Revision, uuid.NewString()} }

func TestTaskRaceAndTakeover(t *testing.T) {
	d, u, r, a, b := taskSetup(t)
	ctx := t.Context()
	task, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, a)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		agent Agent
		cmd   TaskCommand
		task  Task
		err   error
	}
	results := make(chan result, 2)
	gate := make(chan struct{})
	for _, w := range []Agent{a, b} {
		go func() {
			c := command(task)
			<-gate
			got, err := d.ChangeLease(ctx, u.ID, r.ID, "claim", c, w)
			results <- result{w, c, got, err}
		}()
	}
	close(gate)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, ErrTaskConflict) {
		t.Fatal(winner.err, loser.err)
	}
	change := func(action string, c TaskCommand, w Agent, want error) Task {
		t.Helper()
		got, err := d.ChangeLease(ctx, u.ID, r.ID, action, c, w)
		if !errors.Is(err, want) {
			t.Fatalf("%s: %v want %v", action, err, want)
		}
		return got
	}
	retry := change("claim", winner.cmd, winner.agent, nil)
	if retry.Revision != 2 || !retry.Deadline.Equal(*winner.task.Deadline) {
		t.Fatal("claim extended on replay")
	}
	if list, err := d.DiscoverTasks(ctx, u.ID, b); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	other, _ := winner.agent.access.Agent(uuid.NewString())
	change("renew", command(retry), other, ErrTaskConflict)
	change("release", command(retry), loser.agent, ErrTaskConflict)
	next := change("renew", command(retry), winner.agent, nil)
	change("claim", winner.cmd, winner.agent, ErrTaskConflict)
	if _, err = d.db.Exec(ctx, "UPDATE agent_tasks SET deadline=now()-interval '1 second' WHERE task_id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	change("renew", command(next), winner.agent, ErrTaskConflict)
	list, err := d.DiscoverTasks(ctx, u.ID, loser.agent)
	if err != nil || len(list) != 1 || list[0].Revision != next.Revision {
		t.Fatal(list, err)
	}
	taken := change("claim", command(list[0]), loser.agent, nil)
	change("release", command(next), winner.agent, ErrTaskConflict)
	released := change("release", command(taken), loser.agent, nil)
	if released.State != "ready" {
		t.Fatal(released)
	}
	change("claim", command(released), winner.agent, nil)
	change("renew", command(next), winner.agent, ErrTaskConflict)
}

func TestTaskCompletion(t *testing.T) {
	d, u, r, a, b := taskSetup(t)
	ctx := t.Context()
	task, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, a)
	if err != nil {
		t.Fatal(err)
	}
	claim := func(w Agent, task Task) Task {
		got, err := d.ChangeLease(ctx, u.ID, r.ID, "claim", command(task), w)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	old := claim(a, task)
	if _, err = d.db.Exec(ctx, "UPDATE agent_tasks SET deadline=now()-interval '1 second' WHERE task_id=$1", task.ID); err != nil {
		t.Fatal(err)
	}
	current := claim(b, old)
	if _, err = d.AppendAsAgent(ctx, u.ID, r.ID, uuid.NewString(), []byte("stale"), 1024, a); !errors.Is(err, ErrTaskConflict) {
		t.Fatal(err)
	}
	finish := func(w Agent, c TaskCommand, body string, max int64, want error) AppendResult {
		t.Helper()
		got, err := d.CompleteTask(ctx, u.ID, r.ID, c, []byte(body), max, w)
		if !errors.Is(err, want) {
			t.Fatalf("got %v want %v", err, want)
		}
		return got
	}
	finish(a, command(old), "stale", 1024, ErrTaskConflict)
	finish(a, command(current), "spoof", 1024, ErrTaskConflict)
	c := command(current)
	finish(b, c, "ok", 1, ErrAppendLimit)
	first := finish(b, c, "ok", 1024, nil)
	retry := finish(b, c, "ok", 1024, nil)
	if first.Replayed || !retry.Replayed || first.Version != retry.Version {
		t.Fatal(first, retry)
	}
	finish(b, c, "changed", 1024, ErrAppendConflict)
	finish(b, command(current), "again", 1024, ErrTaskConflict)
	if _, body := readCurrent(t, d, u, r.ID); body != "answer=42\nok" {
		t.Fatal(body)
	}
	if list, err := d.DiscoverTasks(ctx, u.ID, a); err != nil || len(list) > 0 {
		t.Fatal(list, err)
	}
	newTask, err := d.PublishTask(ctx, u.ID, r.ID, first.Version, a)
	if err != nil || newTask.ID == task.ID {
		t.Fatal(err)
	}
	active := claim(b, newTask)
	if err = d.UpdateResource(ctx, u.ID, r.ID, r.Name, r.Filename, []byte("replacement"), ""); err != nil {
		t.Fatal(err)
	}
	finish(b, command(active), "obsolete", 1024, ErrTaskConflict)
}

func TestTaskFolderBoundary(t *testing.T) {
	d, u, r, a, b := taskSetup(t)
	ctx := t.Context()
	root := a.access.FolderID
	child, err := d.CreateFolder(ctx, u.ID, root, "child")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.MoveResource(ctx, u.ID, r.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	task, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, a)
	if err != nil {
		t.Fatal(err)
	}
	_, sub := projectGrant(t, d, u, child.ID, "read append")
	other, _ := sub.Agent("")
	if tasks, err := d.DiscoverTasks(ctx, u.ID, other); err != nil || len(tasks) != 0 {
		t.Fatal(tasks, err)
	}
	if _, err = d.ChangeLease(ctx, u.ID, r.ID, "claim", command(task), other); !errors.Is(err, ErrTaskConflict) {
		t.Fatal(err)
	}
	lease, err := d.ChangeLease(ctx, u.ID, r.ID, "claim", command(task), b)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"", root} {
		if err = d.MoveFolder(ctx, u.ID, child.ID, target); err != nil {
			t.Fatal(err)
		}
		if _, err = d.CompleteTask(ctx, u.ID, r.ID, command(lease), []byte("late"), 1024, b); err == nil {
			t.Fatal("lease survived departure")
		}
	}
}

func TestTaskRevoke(t *testing.T) {
	d, u, r, a, b := taskSetup(t)
	ctx := t.Context()
	task, err := d.PublishTask(ctx, u.ID, r.ID, r.Version, a)
	if err != nil {
		t.Fatal(err)
	}
	held, err := d.ChangeLease(ctx, u.ID, r.ID, "claim", command(task), b)
	if err != nil {
		t.Fatal(err)
	}
	if err = d.RevokeOAuthGrant(ctx, u.ID, b.access.GrantID); err != nil {
		t.Fatal(err)
	}
	if _, err = d.CompleteTask(ctx, u.ID, r.ID, command(held), []byte("late"), 1024, b); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	tasks, err := d.DiscoverTasks(ctx, u.ID, a)
	if err != nil || len(tasks) != 1 || tasks[0].Revision <= held.Revision {
		t.Fatal(tasks, err)
	}
	if _, err = d.ChangeLease(ctx, u.ID, r.ID, "claim", command(tasks[0]), a); err != nil {
		t.Fatal(err)
	}
}
