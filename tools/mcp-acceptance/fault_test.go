package acceptance

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Only intercept completion calls made by the resident binaries. Never
// capture HTTP headers or token requests. The first response is blocked
// before dispatch, the second is lost after the real handler commits.
type faultGate struct {
	attempts atomic.Int32
	first    chan obj
	unblock  chan struct{}
	results  chan completion
}
type completion struct {
	args     obj
	version  int
	replayed bool
}

func newGate() *faultGate {
	return &faultGate{first: make(chan obj, 1), unblock: make(chan struct{}), results: make(chan completion, 4)}
}
func (g *faultGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" || r.Header.Get("Mcp-Name") != "complete_task" {
			next.ServeHTTP(w, r)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var q struct{ Params struct{ Arguments obj } }
		if err != nil || json.Unmarshal(data, &q) != nil {
			w.WriteHeader(400)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		n := g.attempts.Add(1)
		if n == 1 {
			g.first <- q.Params.Arguments
			select {
			case <-g.unblock:
			case <-r.Context().Done():
			}
			w.WriteHeader(503)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		var reply struct {
			Result struct {
				Data struct {
					Version  int
					Replayed bool
				} `json:"structuredContent"`
			}
		}
		if json.Unmarshal(rec.Body.Bytes(), &reply) != nil || reply.Result.Data.Version == 0 {
			w.WriteHeader(400)
			return
		}
		select {
		case g.results <- completion{q.Params.Arguments, reply.Result.Data.Version, reply.Result.Data.Replayed}:
		default:
		}
		if n == 2 {
			w.WriteHeader(503)
			return
		}
		for key, values := range rec.Header() {
			w.Header()[key] = values
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	})
}

func TestFaultGate(t *testing.T) {
	g := newGate()
	close(g.unblock)
	var calls int
	handler := g.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(obj{"result": obj{"structuredContent": obj{"version": 2, "replayed": calls > 1}}})
	}))
	for i, want := range []int{503, 503, 200} {
		req := httptest.NewRequest("POST", "/mcp", bytes.NewBufferString(`{"params":{"arguments":{"text":"ok"}}}`))
		req.Header.Set("Mcp-Name", "complete_task")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want || calls != i {
			t.Fatal("fault boundary", i)
		}
	}
	if (<-g.first)["text"] != "ok" || (<-g.results).replayed || !(<-g.results).replayed {
		t.Fatal("incorrect capture")
	}
}
