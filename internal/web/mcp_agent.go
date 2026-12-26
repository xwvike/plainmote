package web

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"plainmote/internal/store"
)

var agentInstance = mcpDescribed(mcpStringOut, "Stable lowercase UUID per consumer. Omitting it shares one cursor within this grant.")
var agentFile = mcpDescribed(mcpStringOut, "Full resource UUID (case-insensitive). Reuse the id returned by list_resources or create_resource.")
var authorOut = mcpObjectOut([]string{"agent_id", "instance_id", "start", "end", "version", "at"}, map[string]any{
	"agent_id": mcpStringOut, "instance_id": mcpStringOut, "start": mcpIntegerOut, "end": mcpIntegerOut, "version": mcpIntegerOut, "at": mcpTimeOut,
})

// Keep each tool's argument allowlist identical to the advertised schema.
func agentTool(name, title, description string, required []string, fields, output, annotations map[string]any, run func(*App, mcpExchange, store.Agent, agentArgs) (mcpOutcome, error)) *mcpTool {
	fields["instance_id"] = agentInstance
	schema := mcpObjectOut(required, fields)
	schema["additionalProperties"] = false
	return &mcpTool{Name: name, Title: title, Description: description, InputSchema: schema, OutputSchema: output, Annotations: annotations,
		run: func(a *App, x mcpExchange, args json.RawMessage) (mcpOutcome, error) {
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			var values map[string]json.RawMessage
			if !utf8.Valid(args) || json.Unmarshal(args, &values) != nil || values == nil {
				return mcpProblem("invalid_arguments: Invalid arguments.")
			}
			for key, val := range values {
				if fields[key] == nil || string(val) == "null" {
					return mcpProblem("invalid_arguments: Unexpected or null argument.")
				}
			}
			for _, key := range required {
				if values[key] == nil {
					return mcpProblem("invalid_arguments: Missing %s.", key)
				}
			}
			var in agentArgs
			if problem := mcpArguments(args, &in); problem != "" {
				return mcpProblem("%s", problem)
			}
			if fields["resource"] != nil {
				id, err := uuid.Parse(in.Resource)
				if err != nil || id == uuid.Nil || !strings.EqualFold(id.String(), in.Resource) {
					return mcpProblem("invalid_arguments: Use a full resource UUID from list_resources or create_resource.")
				}
				in.Resource = id.String()
			}
			agent, err := x.access.Agent(in.Instance)
			if err != nil {
				return mcpStoreProblem(err)
			}
			return run(a, x, agent, in)
		}}
}

type agentArgs struct {
	Resource string `json:"resource"`
	Instance string `json:"instance_id"`
	Request  string `json:"request_id"`
	Text     string `json:"text"`
	Limit    *int   `json:"limit"`
	Resync   bool   `json:"resync"`
	Ack      string `json:"ack"`
}

var mcpCollaborationTools = append(mcpTools[:len(mcpTools):len(mcpTools)],
	agentTool("agent_identity", "Identify this connection", "Return this OAuth grant ID, instance and scope. The instance is self-selected.", []string{}, map[string]any{},
		mcpObjectOut([]string{"agent_id", "instance_id", "scope"}, map[string]any{"agent_id": mcpStringOut, "instance_id": mcpStringOut, "folder_id": mcpStringOut, "scope": mcpStringOut}), readOnlyTool, (*App).agentIdentity),
	agentTool("append_resource", "Append text", "Append 1–65536 UTF-8 bytes as-is (include desired newlines). Advances version without creating a separate history snapshot; shared links reflect additions immediately. Use a fresh UUID per call; retry identical arguments within 24h.", []string{"resource", "request_id", "text"},
		map[string]any{"resource": agentFile, "request_id": mcpStringOut, "text": mcpStringOut},
		mcpObjectOut([]string{"agent_id", "instance_id", "version", "replayed"}, map[string]any{"agent_id": mcpStringOut, "instance_id": mcpStringOut, "version": mcpIntegerOut, "replayed": mcpBooleanOut}),
		map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true}, (*App).agentAppend),
	agentTool("read_increments", "Read unconfirmed text", "Read unconfirmed UTF-8 bytes from the last acknowledged offset. Process before calling ack_increments; pass resync=true only after resync_required.", []string{"resource"},
		map[string]any{"resource": agentFile, "limit": map[string]any{"type": "integer", "minimum": 4, "maximum": store.MaxAppendBytes, "default": mcpReadChunk}, "resync": mcpBooleanOut},
		mcpObjectOut([]string{"text", "version", "start", "end", "more"}, map[string]any{"text": mcpStringOut, "version": mcpIntegerOut, "start": mcpIntegerOut, "end": mcpIntegerOut, "more": mcpBooleanOut, "ack": mcpStringOut, "authors": map[string]any{"type": "array", "items": authorOut}, "authors_truncated": mcpBooleanOut}), readOnlyTool, (*App).agentRead),
	agentTool("ack_increments", "Confirm file read position", "Commit this reader's byte offset using the ack token returned by read_increments.", []string{"resource", "ack"},
		map[string]any{"resource": agentFile, "ack": mcpStringOut}, mcpObjectOut([]string{"position"}, map[string]any{"position": mcpIntegerOut}),
		map[string]any{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false, "idempotentHint": true}, (*App).agentAck),
)

func (a *App) agentIdentity(x mcpExchange, agent store.Agent, _ agentArgs) (mcpOutcome, error) {
	return mcpOutcome{structured: map[string]any{"agent_id": x.access.GrantID, "instance_id": agent.Instance, "folder_id": x.access.FolderID, "scope": x.access.Scope}}, nil
}
func (a *App) agentAppend(x mcpExchange, agent store.Agent, in agentArgs) (mcpOutcome, error) {
	result, err := a.db.AppendAsAgent(x.r.Context(), x.user.ID, in.Resource, in.Request, []byte(in.Text), a.cfg.MaxContent, agent)
	if err != nil {
		return agentProblem(err)
	}
	return mcpOutcome{structured: map[string]any{"agent_id": x.access.GrantID, "instance_id": agent.Instance, "version": result.Version, "replayed": result.Replayed}}, nil
}
func (a *App) agentRead(x mcpExchange, agent store.Agent, in agentArgs) (mcpOutcome, error) {
	limit := mcpReadChunk
	if in.Limit != nil {
		limit = *in.Limit
	}
	page, err := a.db.ReadAgentPage(x.r.Context(), x.user.ID, in.Resource, agent, limit, in.Resync)
	if err != nil {
		return agentProblem(err)
	}
	return mcpOutcome{structured: page}, nil
}
func (a *App) agentAck(x mcpExchange, agent store.Agent, in agentArgs) (mcpOutcome, error) {
	position, err := a.db.AckAgentPage(x.r.Context(), x.user.ID, in.Resource, agent, in.Ack)
	if err != nil {
		return agentProblem(err)
	}
	return mcpOutcome{structured: map[string]any{"position": position}}, nil
}
func agentProblem(err error) (mcpOutcome, error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return mcpProblem("not_found: Resource unavailable for collaboration.")
	case errors.Is(err, store.ErrNotAppendable):
		return mcpProblem("read_only_resource: Resource unavailable for collaboration.")
	case errors.Is(err, store.ErrAppendConflict):
		return mcpProblem("idempotency_conflict: request UUID already used.")
	case errors.Is(err, store.ErrResync):
		return mcpProblem("resync_required: invalid acknowledgement or replaced resource. Read again with resync=true.")
	case errors.Is(err, store.ErrProgressConflict):
		return mcpProblem("progress_conflict: read again.")
	case errors.Is(err, store.ErrAppendLimit), errors.Is(err, store.ErrQuotaExceeded):
		return mcpProblem("content_too_large: Append or storage limit reached.")
	default:
		return mcpStoreProblem(err)
	}
}
