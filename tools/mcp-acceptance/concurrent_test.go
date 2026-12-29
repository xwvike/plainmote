package acceptance

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"plainmote/internal/store"
)

func TestConcurrentLog(t *testing.T) {
	f := start(t)
	t.Cleanup(func() {
		_, err := f.db.Prune(context.Background(), 0, time.Now().Add(3*time.Minute))
		if err != nil {
			t.Error(err)
		}
	})
	dev := f.developer(t, f.grant(t, "Developer", "read write append"))
	qa := f.reviewer(t, f.grant(t, "Reviewer", "read append"))
	id := dev.call(t, "create_resource", obj{"filename": "log.txt", "content": "开始\n"})["id"]
	args := obj{"resource": id}
	const rounds = 8
	lines := make([]string, 1+2*rounds)
	lines[0] = "开始\n"
	type result struct {
		index  int
		data   obj
		failed bool
		err    error
	}
	var last obj
	for i := range rounds {
		start := make(chan struct{})
		results := make(chan result, 2)
		clients := []client{dev, qa}
		requests := []obj{appendArgs(id, fmt.Sprintf("开发%d📝\n", i)), appendArgs(id, fmt.Sprintf("验收%d✅\n", i))}
		for j, c := range clients {
			go func() {
				<-start
				data, failed, err := c(t.Context(), "append_resource", requests[j])
				results <- result{j, data, failed, err}
			}()
		}
		close(start)
		pair := []result{<-results, <-results}
		for _, r := range pair {
			must(t, r.err)
			if r.failed || r.data["replayed"] != false {
				t.Fatal("first delivery")
			}
			v := int(r.data["version"].(float64))
			if v < 2 || v > len(lines) || lines[v-1] != "" {
				t.Fatal("duplicate or missing version")
			}
			req := requests[r.index]
			lines[v-1] = req["text"].(string)
			retry := clients[r.index].call(t, "append_resource", req)
			if retry["replayed"] != true || retry["version"] != r.data["version"] {
				t.Fatal("invalid receipt")
			}
		}
		last = requests[0]
	}
	qa.rejected(t, "append_resource", last)
	dev.rejected(t, "append_resource", obj{"resource": id, "request_id": last["request_id"], "text": "changed"})
	want := strings.Join(lines, "")
	if dev.call(t, "read_resource", args)["text"] != want {
		t.Fatal("write lost or duplicated")
	}
	stale := qa.call(t, "read_increments", obj{"resource": id, "limit": 23})
	var got strings.Builder
	for i := 0; ; i++ {
		page := qa.call(t, "read_increments", obj{"resource": id, "limit": 13})
		part := page["text"].(string)
		if part == "" || !utf8.ValidString(part) || len(part) > 13 || page["start"] != float64(got.Len()) {
			t.Fatal("invalid page")
		}
		got.WriteString(part)
		if page["end"] != float64(got.Len()) || got.Len() > len(want) {
			t.Fatal("invalid byte offset")
		}
		qa.ack(t, id, page)
		if i == 0 {
			qa.rejected(t, "ack_increments", obj{"resource": id, "ack": stale["ack"]})
			if os.Getenv("PLAINMOTE_TEST_D2") == "1" {
				for _, to := range []string{"object", "inline"} {
					report, err := f.db.MigrateBodies(t.Context(), store.Migration{To: to, Apply: true, Limit: 100})
					if err == nil || report.Moved != 0 {
						t.Fatal("D2 allowed legacy migration: " + to)
					}
				}
				report, err := f.db.MigrateBodies(t.Context(), store.Migration{To: "d2", ResourceID: id.(string), Apply: true, Limit: 100})
				must(t, err)
				if report.Candidates != 0 {
					t.Fatal("new log still needs D2 migration")
				}
				for v := 1; v <= len(lines); v++ {
					snapshot := dev.call(t, "read_resource", obj{"resource": id, "version": v})
					if snapshot["text"] != strings.Join(lines[:v], "") {
						t.Fatalf("wrong concurrent log at version %d", v)
					}
				}
			} else {
				for _, to := range []string{"object", "inline", "object"} {
					report, err := f.db.MigrateBodies(t.Context(), store.Migration{To: to, Apply: true, Limit: 100})
					must(t, err)
					if report.Moved == 0 || dev.call(t, "read_resource", args)["text"] != want {
						t.Fatal("migration: " + to)
					}
				}
			}
			if dev.call(t, "append_resource", last)["replayed"] != true {
				t.Fatal("lost receipt")
			}
		}
		if page["more"] == false {
			break
		}
	}
	if got.String() != want || dev.call(t, "read_increments", args)["text"] != want {
		t.Fatal("consumer progress")
	}
	dev.call(t, "update_resource", obj{"resource": id, "base_version": len(lines), "content": "restart"})
	qa.rejected(t, "read_increments", args)
	fresh := qa.call(t, "read_increments", obj{"resource": id, "resync": true})
	if fresh["text"] != "restart" {
		t.Fatal("resync")
	}
	qa.ack(t, id, fresh)
}

func TestRestoreAcrossClients(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Writer", "read write"))
	qa := f.reviewer(t, f.grant(t, "Reviewer", "read write"))
	id := dev.call(t, "create_resource", obj{"filename": "restore.md", "content": "原文\r\n"})["id"]
	dev.call(t, "update_resource", obj{"resource": id, "base_version": 1, "content": "rewrite"})
	args := obj{"resource": id, "base_version": 2, "version": 1}
	if got := qa.call(t, "restore_version", args); got["restored_from"] != float64(1) || got["version"] != float64(3) {
		t.Fatal(got)
	}
	if got := dev.call(t, "restore_version", args); got["new_version"] != false {
		t.Fatal(got)
	}
	if got := dev.call(t, "read_resource", obj{"resource": id}); got["text"] != "原文\r\n" {
		t.Fatal(got)
	}
}
