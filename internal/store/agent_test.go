package store

import (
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
