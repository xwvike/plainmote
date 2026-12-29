package store

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// NormalizeVersionMessage applies the same single-line rule to all MCP writes.
func NormalizeVersionMessage(note string) (string, error) {
	if !utf8.ValidString(note) || utf8.RuneCountInString(note) > 200 || strings.IndexFunc(note, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
	}) >= 0 {
		return "", refusal("message must be a single line of at most 200 characters.")
	}
	return strings.TrimSpace(note), nil
}

type AgentAppendOptions struct {
	// Pin the target when a name, prefix or URL was resolved by the caller.
	Resolved bool
	Message  string
}

type agentWrite struct {
	agent     Agent
	owner, id string
	options   AgentAppendOptions
}

func (d *Store) AppendAsAgent(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64, agent Agent) (AppendResult, error) {
	return d.AppendAsAgentWithOptions(ctx, owner, id, requestID, data, maxContent, agent, AgentAppendOptions{})
}

func (d *Store) AppendAsAgentWithOptions(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64, agent Agent, options AgentAppendOptions) (AppendResult, error) {
	note, err := NormalizeVersionMessage(options.Message)
	if err != nil {
		return AppendResult{}, err
	}
	options.Message = note
	return d.appendResource(ctx, owner, id, requestID, data, maxContent, &agentWrite{agent: agent, owner: owner, id: id, options: options})
}

func (w *agentWrite) authorize(ctx context.Context, tx pgx.Tx) (string, error) {
	a := w.agent
	if a.access.FolderID != "" {
		if err := checkProjectTx(a.access.ProjectContext(ctx), tx, w.owner, w.id); err != nil {
			return "", err
		}
	} else if err := a.check(ctx, tx, w.owner); err != nil {
		return "", err
	}
	return ":" + a.access.GrantID + ":" + a.Instance, nil
}

func (w *agentWrite) pinTarget(ctx context.Context, tx pgx.Tx, request uuid.UUID) error {
	// quotaGate serializes writes by owner. Commit the binding and
	// receipt together or roll them both back on any error.
	tag, err := tx.Exec(ctx, `INSERT INTO agent_append_targets(grant_id,request_id,resource_id)
 VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, w.agent.access.GrantID, request, w.id)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	var same bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM agent_append_targets
 WHERE grant_id=$1 AND request_id=$2 AND resource_id=$3)`, w.agent.access.GrantID, request, w.id).Scan(&same); err != nil {
		return err
	}
	if !same {
		return ErrAppendConflict
	}
	return nil
}
