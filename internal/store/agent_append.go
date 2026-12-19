package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type agentWrite struct {
	agent     Agent
	owner, id string
}

func (d *Store) AppendAsAgent(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64, agent Agent) (AppendResult, error) {
	return d.appendResource(ctx, owner, id, requestID, data, maxContent, &agentWrite{agent: agent, owner: owner, id: id})
}

func (w *agentWrite) authorize(ctx context.Context, tx pgx.Tx) (string, error) {
	a := w.agent
	if a.access.FolderID != "" {
		if err := checkProjectTx(a.access.ProjectContext(ctx), tx, w.owner, w.id, OAuthScopeAppend); err != nil {
			return "", err
		}
	} else if err := a.check(ctx, tx, w.owner, OAuthScopeAppend); err != nil {
		return "", err
	}
	return ":" + a.access.GrantID + ":" + a.Instance, nil
}

func (w *agentWrite) protectHistory() bool {
	return w.agent.access.FolderID != "" || !w.agent.access.Has(OAuthScopeWrite)
}

func (w *agentWrite) prepare(ctx context.Context, tx pgx.Tx, head currentContent, at time.Time, data []byte) ([]byte, error) {
	return data, nil
}
