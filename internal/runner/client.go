// Package runner implements a single, folder-scoped PlainMote worker.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

type object = map[string]any
type Session struct {
	Origin, Client, Folder string
	Access                 string `json:"access_token"`
	Refresh                string `json:"refresh_token"`
}
type Client struct {
	session  Session
	path     string
	instance string
}

var (
	ErrAuth   = errors.New("agent authorization invalid or refresh uncertain; sign in again")
	errRemote = errors.New("MCP operation refused")
	errRetry  = errors.New("service unavailable")
)

func validOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && u.Hostname() != "" && u.User == nil && origin == u.Scheme+"://"+u.Host && (u.Scheme == "https" || u.Scheme == "http" && u.Hostname() == "127.0.0.1")
}

func Open(path string) (*Client, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
		return nil, ErrAuth
	}
	data, err := os.ReadFile(path)
	var s Session
	if err != nil || json.Unmarshal(data, &s) != nil || !validOrigin(s.Origin) || s.Access == "" || s.Refresh == "" || s.Client == "" || !canonical(s.Folder) {
		return nil, ErrAuth
	}
	return &Client{session: s, path: path, instance: uuid.NewString()}, nil
}

func canonical(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id != uuid.Nil && id.String() == s
}

func (c *Client) save() error {
	f, err := os.CreateTemp(filepath.Dir(c.path), ".session-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(c.session)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), c.path)
}

var transport = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (c *Client) post(ctx context.Context, path, kind string, body io.Reader, tool string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", c.session.Origin+path, body)
	if err != nil {
		return ErrAuth
	}
	req.Header.Set("Content-Type", kind)
	if tool != "" {
		req.Header.Set("Authorization", "Bearer "+c.session.Access)
		req.Header.Set("MCP-Protocol-Version", protocol)
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", tool)
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	res, err := transport.Do(req)
	if err != nil {
		return errRetry
	}
	defer res.Body.Close()
	if res.StatusCode == 401 {
		return ErrAuth
	}
	if res.StatusCode == 429 || res.StatusCode >= 500 {
		return errRetry
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return errRemote
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil || json.Unmarshal(b, out) != nil {
		return errRetry
	}
	return nil
}

func (c *Client) exchange(ctx context.Context, form url.Values) error {
	form.Set("client_id", c.session.Client)
	form.Set("resource", c.session.Origin+"/mcp")
	var tokens struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Scope   string
	}
	if c.post(ctx, "/oauth/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()), "", &tokens) != nil || tokens.Access == "" || tokens.Refresh == "" || tokens.Scope != "read append" {
		return ErrAuth
	}
	c.session.Access, c.session.Refresh = tokens.Access, tokens.Refresh
	return nil
}

const protocol = "2026-07-28"

// A single event loop owns the token pair, including during heartbeats.
// Never retry a refresh after an ambiguous response: reuse revokes the grant.
func (c *Client) call(ctx context.Context, tool string, args object, out any) error {
	params := object{"name": tool, "arguments": args, "_meta": object{"io.modelcontextprotocol/protocolVersion": protocol, "io.modelcontextprotocol/clientCapabilities": object{}}}
	data, err := json.Marshal(object{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": params})
	if err != nil {
		return errRemote
	}
	for attempt := 0; attempt < 2; attempt++ {
		var result struct {
			ID     int
			Result struct {
				Failed bool            `json:"isError"`
				Data   json.RawMessage `json:"structuredContent"`
			}
		}
		err = c.post(ctx, "/mcp", "application/json", bytes.NewReader(data), tool, &result)
		if err == ErrAuth && attempt == 0 {
			if c.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.session.Refresh}}) != nil || c.save() != nil {
				return ErrAuth
			}
			continue
		}
		if err != nil {
			return err
		}
		if result.ID != 1 || result.Result.Failed || len(result.Result.Data) == 0 || json.Unmarshal(result.Result.Data, out) != nil {
			return errRemote
		}
		return nil
	}
	return ErrAuth
}

func (c *Client) verify(ctx context.Context) error {
	var who struct {
		Folder string `json:"folder_id"`
		Scope  string
	}
	if err := c.call(ctx, "agent_identity", object{"instance_id": c.instance}, &who); err != nil {
		return err
	}
	if !canonical(who.Folder) || who.Scope != "read append" || c.session.Folder != "" && who.Folder != c.session.Folder {
		return ErrAuth
	}
	c.session.Folder = who.Folder
	return nil
}
