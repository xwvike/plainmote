package store

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testAgent(t *testing.T, d *Store, u User, scope string) Agent {
	t.Helper()
	ctx := context.Background()
	c, err := d.RegisterOAuthClient(ctx, "Agent", "", []string{"https://example.test/cb"}, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	tokens := grantFor(t, d, u.ID, c, scope)
	_, access, err := d.OAuthAccessUser(ctx, tokens.AccessToken, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a, err := access.Agent("")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAgentAppend(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	a, b := testAgent(t, d, u, "append"), testAgent(t, d, u, "read append")
	key := uuid.NewString()
	add := func(agent Agent, key string) (AppendResult, error) {
		return d.AppendAsAgent(ctx, u.ID, r.ID, key, []byte("hi"), 1024, agent)
	}
	if _, err := add(testAgent(t, d, u, "read write share"), key); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var results [2]AppendResult
	for i, agent := range []Agent{a, b} {
		wg.Go(func() {
			k := []string{key, uuid.NewString()}[i]
			v, err := add(agent, k)
			if err != nil {
				t.Error(err)
				return
			}
			results[i] = v
			if replay, err := add(agent, k); err != nil || !replay.Replayed || v.Version != replay.Version {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if results[0].Version == results[1].Version {
		t.Fatal("duplicate revision")
	}
	if _, err := add(b, key); !errors.Is(err, ErrAppendConflict) {
		t.Fatal(err)
	}
	if _, err := d.AppendResource(ctx, u.ID, r.ID, key, []byte("hi"), 1024); !errors.Is(err, ErrAppendConflict) {
		t.Fatal(err)
	}
	if err := d.RevokeOAuthGrant(ctx, u.ID, a.access.GrantID); err != nil {
		t.Fatal(err)
	}
	if _, err := add(a, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, got := readCurrent(t, d, u, r.ID); got != "answer=42\nhihi" {
		t.Fatal(got)
	}
}

func TestAgentProgress(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := context.Background()
	a, b := testAgent(t, d, u, "read append"), testAgent(t, d, u, "read")
	sibling, err := a.access.Agent(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	page := func(agent Agent, n int, resync bool) Delivery {
		p, err := d.ReadAgentPage(ctx, u.ID, r.ID, agent, n, resync)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	ack := func(agent Agent, p Delivery) error {
		_, err := d.AckAgentPage(ctx, u.ID, r.ID, agent, p.Ack)
		return err
	}
	first, second := page(a, 4, false), page(a, 8, false)
	if first.Text != "answ" || second.Start != 0 || !first.More {
		t.Fatal("read advanced")
	}
	for _, other := range []Agent{b, sibling} {
		if !errors.Is(ack(other, first), ErrResync) {
			t.Fatal("accepted foreign ack")
		}
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, first.Ack+"!"); !errors.Is(err, ErrResync) {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var results [2]error
	for i, p := range []Delivery{first, second} {
		wg.Go(func() { results[i] = ack(a, p) })
	}
	wg.Wait()
	winner := first
	if results[1] == nil {
		winner = second
	}
	if (results[0] == nil) == (results[1] == nil) || !errors.Is(errors.Join(results[:]...), ErrProgressConflict) {
		t.Fatal(results)
	}
	if err := ack(a, winner); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AppendAsAgent(ctx, u.ID, r.ID, uuid.NewString(), []byte("报告📝"), 1024, sibling); err != nil {
		t.Fatal(err)
	}
	migrateBatch(t, d, "object", true, 1, 1)
	next := page(a, 64, false)
	if next.Start != winner.End || next.Text != "answer=42\n报告📝"[winner.End:] || len(next.Authors) != 1 || next.Authors[0].AgentID != a.access.GrantID || next.Authors[0].Instance != sibling.Instance || next.Authors[0].Start != 10 {
		t.Fatal(next)
	}
	if err := ack(a, next); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(ack(a, winner), ErrProgressConflict) {
		t.Fatal("rewound")
	}
	if p := page(a, 64, false); p.Text != "" || p.Ack != "" {
		t.Fatal("not caught up")
	}
	if page(b, 64, false).Start != 0 || page(sibling, 64, false).Start != 0 {
		t.Fatal("shared position")
	}
	save(t, d, u, r, "replacement")
	if !errors.Is(ack(a, next), ErrResync) {
		t.Fatal("stale ack")
	}
	if _, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 64, false); !errors.Is(err, ErrResync) {
		t.Fatal(err)
	}
	fresh := page(a, 64, true)
	if fresh.Text != "replacement" || len(fresh.Authors) != 0 || ack(a, fresh) != nil {
		t.Fatal("resync")
	}
	if err := d.RevokeOAuthGrant(ctx, u.ID, a.access.GrantID); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(ack(a, fresh), ErrNotFound) {
		t.Fatal("revoked")
	}
	var n int
	if err := d.db.QueryRow(ctx, "SELECT count(*) FROM agent_offsets").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestAgentHistoryAndRestart(t *testing.T) {
	ctx := context.Background()
	url, objects := testDatabaseURL(t), newMemoryBlobs()
	open := func() *Store {
		d, err := Open(ctx, url, bytes.Repeat([]byte{7}, 32), objects)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Close)
		return d
	}
	d := open()
	u, err := d.UpsertUser(ctx, "100", "alice", "Alice", "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := d.CreateResource(ctx, u.ID, "file", "log.txt", []byte("original"), "")
	if err != nil {
		t.Fatal(err)
	}
	save(t, d, u, r, "log")
	a := testAgent(t, d, u, "read append")
	setPlanLimits(t, d, 10, 11)
	key := uuid.NewString()
	add := func() (AppendResult, error) { return d.AppendAsAgent(ctx, u.ID, r.ID, key, []byte("entry"), 1024, a) }
	if _, err := add(); !errors.Is(err, ErrAppendLimit) {
		t.Fatal("evicted history", err)
	}
	if n, err := d.HistoryCount(ctx, u.ID, r.ID); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	setPlanLimits(t, d, 10, 1024)
	if v, err := add(); err != nil || v.Replayed {
		t.Fatal(v, err)
	}
	p, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 4, false)
	if err != nil || p.Text != "loge" {
		t.Fatal(err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, p.Ack); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d = open()
	if v, err := add(); err != nil || !v.Replayed {
		t.Fatal(v, err)
	}
	if page, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 4, false); err != nil || page.Text != "ntry" {
		t.Fatal(page, err)
	}
	if _, err := d.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, p.Ack); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := d.PurgeResource(ctx, u.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.db.QueryRow(ctx, "SELECT count(*) FROM agent_offsets").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
