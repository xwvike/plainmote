package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestHeartbeatAndReplay(t *testing.T) {
	for _, lost := range []bool{false, true} {
		brief := task{uuid.NewString(), uuid.NewString(), 1, 1, "ready"}
		renewed := make(chan struct{})
		var calls atomic.Int32
		var receipt atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var q struct{ Params struct{ Arguments object } }
			if json.NewDecoder(r.Body).Decode(&q) != nil {
				t.Error("invalid request")
				return
			}
			args := q.Params.Arguments
			next := brief
			next.State = "leased"
			var data any
			switch r.Header.Get("Mcp-Name") {
			case "claim_task":
				next.Revision++
				data = next
			case "read_resource":
				data = object{"id": brief.Resource, "version": 1, "current_version": 1, "text": "brief"}
			case "renew_task":
				if lost {
					data = nil
					json.NewEncoder(w).Encode(object{"id": 1, "result": object{"isError": true}})
					return
				}
				next.Revision = int64(args["revision"].(float64)) + 1
				data = next
				if next.Revision == 3 {
					close(renewed)
				}
			case "complete_task":
				if lost || args["revision"].(float64) < 3 {
					t.Error("stale result")
				}
				if calls.Add(1) == 1 {
					receipt.Store(args["request_id"])
					w.WriteHeader(503)
					return
				}
				if receipt.Load() != args["request_id"] {
					t.Error("changed receipt")
				}
				data = object{"version": 2, "replayed": true}
			default:
				t.Error("unexpected call")
			}
			json.NewEncoder(w).Encode(object{"id": 1, "result": object{"structuredContent": data}})
		}))
		c := Client{session: Session{Origin: srv.URL, Access: "test"}, instance: uuid.NewString()}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		err := c.work(ctx, brief, func(ctx context.Context, body string) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-renewed:
				return "answer", nil
			}
		}, 25*time.Millisecond)
		cancel()
		srv.Close()
		if lost && (calls.Load() != 0 || err != errRemote) || !lost && (calls.Load() != 2 || err != nil) {
			t.Fatal(lost, err, calls.Load())
		}
	}
}
