package store

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestAgentCheckpointUpgrade(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	a := testAgent(t, d, u, "read")
	page, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 4, false)
	if err != nil || page.ID != r.ID || len(page.Ack) > 80 || !strings.HasPrefix(page.Ack, checkpointPrefix) {
		t.Fatalf("first page, ack length %d, err %v", len(page.Ack), err)
	}
	// Reproduce the exact legacy JSON envelope independently of the new codec.
	var generation string
	if err := d.db.QueryRow(ctx, "SELECT read_generation::text FROM resources WHERE id=$1", r.ID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{
		"Grant": a.access.GrantID, "Instance": a.Instance, "ID": r.ID, "Generation": generation,
		"Previous": "", "Position": 0, "End": page.End,
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := d.cipher.seal("ack:" + string(b))
	if err != nil {
		t.Fatal(err)
	}
	old := base64.RawURLEncoding.EncodeToString(raw)
	other := testAgent(t, d, u, "read")
	sibling, err := a.access.Agent(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{old, page.Ack} {
		for _, reader := range []Agent{other, sibling} {
			if _, err := d.AckAgentPage(ctx, u.ID, r.ID, reader, token); !errors.Is(err, ErrResync) {
				t.Fatal("foreign reader", err)
			}
		}
		if _, err := d.AckAgentPage(ctx, u.ID, uuid.NewString(), a, token); !errors.Is(err, ErrResync) {
			t.Fatal("wrong id", err)
		}
	}
	changed := []byte(page.Ack)
	changed[10] = 'A'
	if page.Ack[10] == 'A' {
		changed[10] = 'B'
	}
	for _, bad := range []string{string(changed), page.Ack[:10], page.Ack + "\n", strings.TrimPrefix(page.Ack, checkpointPrefix), checkpointPrefix + old, strings.Repeat("x", 1025)} {
		if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, bad); !errors.Is(err, ErrResync) {
			t.Fatal("invalid token", err)
		}
	}
	for _, token := range []string{old, page.Ack, old} {
		if pos, err := d.AckAgentPage(ctx, u.ID, r.ID, a, token); err != nil || pos != page.End {
			t.Fatal(pos, err)
		}
	}
	next, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 64, false)
	if err != nil || next.Start != page.End {
		t.Fatal(err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, next.Ack); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, old); !errors.Is(err, ErrProgressConflict) {
		t.Fatal("legacy rewind", err)
	}
	save(t, d, u, r, "x")
	if _, err := d.AckAgentPage(ctx, u.ID, r.ID, a, old); !errors.Is(err, ErrResync) {
		t.Fatal("legacy generation", err)
	}
	resync, err := d.ReadAgentPage(ctx, u.ID, r.ID, a, 64, true)
	if err != nil || resync.Start != 0 || len(resync.Ack) > 105 {
		t.Fatal(err)
	}
	if pos, err := d.AckAgentPage(ctx, u.ID, r.ID, a, resync.Ack); err != nil || pos != 1 {
		t.Fatal(pos, err)
	}
	t.Logf("ack lengths legacy=%d initial=%d continued=%d resync=%d", len(old), len(page.Ack), len(next.Ack), len(resync.Ack))
}

func TestAgentResolvedAppendTargetLifetime(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	a := testAgent(t, d, u, "append")
	request := uuid.NewString()
	add := func(id string) (AppendResult, error) {
		return d.AppendAsAgentWithOptions(ctx, u.ID, id, request, []byte("added"), 1024, a, AgentAppendOptions{Resolved: true})
	}
	if _, err := add(uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := add(r.ID); err != nil {
		t.Fatal("failed write pinned target", err)
	}
	if replay, err := add(r.ID); err != nil || !replay.Replayed {
		t.Fatal(replay, err)
	}
	if _, err := d.TrashResource(ctx, u.ID, r.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := d.PurgeResource(ctx, u.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	replacement, err := d.CreateResource(ctx, u.ID, r.Name, r.Filename, []byte("new"), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := add(replacement.ID); !errors.Is(err, ErrAppendConflict) {
		t.Fatal("redirected retry", err)
	}
	if _, got := readCurrent(t, d, u, replacement.ID); got != "new" {
		t.Fatal(got)
	}
	if _, err := d.db.Exec(ctx, "UPDATE agent_append_targets SET created_at=now()-interval '25 hours'"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Prune(ctx, 0, time.Now()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := d.db.QueryRow(ctx, "SELECT count(*) FROM agent_append_targets").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
