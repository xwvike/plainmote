package store

import (
	"testing"
	"time"
)

func TestUpgradeRetiresOnlyPersonalTokens(t *testing.T) {
	db, u, file := testDatabase(t)
	ctx := t.Context()
	agent := testAgent(t, db, u, "read")
	link, err := db.CreateShare(ctx, u.ID, file.ID, "working", time.Hour, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec(ctx, `CREATE TABLE api_tokens (token_hash text PRIMARY KEY);
 INSERT INTO api_tokens VALUES ('retired');`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.initializeSchema(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var gone bool
	if err := db.db.QueryRow(ctx, "SELECT to_regclass('api_tokens') IS NULL").Scan(&gone); err != nil || !gone {
		t.Fatalf("personal credentials survived upgrade: %v", err)
	}
	if _, err := db.ReadAgentPage(ctx, u.ID, file.ID, agent, 1024, false); err != nil {
		t.Fatalf("MCP read after upgrade: %v", err)
	}
	if got, err := db.ShareLinkResource(ctx, u.ID, link.Token); err != nil || got.ID != file.ID {
		t.Fatalf("share after upgrade: %v", err)
	}
}
