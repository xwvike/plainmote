package acceptance

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func appendArgs(id any, text string) obj {
	return obj{"resource": id, "request_id": uuid.NewString(), "text": text}
}

func (c client) rejected(t *testing.T, name string, args obj) {
	t.Helper()
	data, failed, err := c(t.Context(), name, args)
	must(t, err)
	if !failed || data != nil {
		t.Fatalf("%s expected tool error without data", name)
	}
}

func (c client) ack(t *testing.T, id any, page obj) {
	t.Helper()
	if c.call(t, "ack_increments", obj{"resource": id, "ack": page["ack"]})["position"] != page["end"] {
		t.Fatal("wrong checkpoint")
	}
}

func TestHandoff(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Developer", "read write share append", f.project))
	review := f.grant(t, "Reviewer", "read append", f.project)
	author := dev.call(t, "agent_identity", obj{})["agent_id"]
	report := dev.call(t, "create_resource", obj{"filename": "report.json", "content": `{"passed":12,"total":12}`, "tags": []string{"build"}})
	id := dev.call(t, "create_resource", obj{"filename": "discussion.md", "content": "交接📝\n"})["id"]
	args := obj{"resource": id}
	link := dev.call(t, "share_resource", args)["url"].(string)
	line, err := json.Marshal(obj{"report": report["id"], "version": report["version"]})
	must(t, err)
	dev.call(t, "append_resource", appendArgs(id, string(line)+"\n"))
	dev.call(t, "update_resource", obj{"resource": report["id"], "base_version": 1, "content": `{"passed":12,"total":13}`})
	dev.rejected(t, "update_resource", obj{"resource": id, "base_version": 1, "content": "lost update"})
	var first obj
	var reviewer any
	if !t.Run("disconnectBeforeAck", func(t *testing.T) {
		qa := f.reviewer(t, review)
		reviewer = qa.call(t, "agent_identity", obj{})["agent_id"]
		found := qa.call(t, "list_resources", obj{"tag": "build"})["resources"].([]any)
		if len(found) != 1 || found[0].(obj)["id"] != report["id"] {
			t.Fatal("tag search")
		}
		first = qa.call(t, "read_increments", args)
		if first["text"] != "交接📝\n"+string(line)+"\n" || first["authors"].([]any)[0].(obj)["agent_id"] != author {
			t.Fatal("handoff")
		}
	}) {
		return
	}
	refreshed := f.token(t, review.Client, "read append", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {review.Refresh}})
	qa := f.reviewer(t, refreshed)
	page := qa.call(t, "read_increments", args)
	if qa.call(t, "agent_identity", obj{})["agent_id"] != reviewer || page["text"] != first["text"] {
		t.Fatal("redelivery after reconnect")
	}
	var task obj
	must(t, json.Unmarshal([]byte(strings.TrimPrefix(page["text"].(string), "交接📝\n")), &task))
	ref := obj{"resource": task["report"]}
	snapshot := qa.call(t, "read_resource", obj{"resource": task["report"], "version": task["version"]})
	var totals struct{ Passed, Total int }
	must(t, json.Unmarshal([]byte(snapshot["text"].(string)), &totals))
	if totals.Total != 12 || totals.Passed != totals.Total || snapshot["version"] != float64(1) || snapshot["current_version"] != float64(2) {
		t.Fatal("reviewed wrong build")
	}
	if len(qa.call(t, "list_versions", ref)["versions"].([]any)) != 2 || qa.call(t, "diff_versions", ref)["added"] != float64(1) {
		t.Fatal("history")
	}
	const verdict = "PASS v1 12/12\n"
	reply := appendArgs(id, verdict)
	qa.call(t, "append_resource", reply)
	if qa.call(t, "append_resource", reply)["replayed"] != true {
		t.Fatal("duplicate verdict")
	}
	qa.ack(t, id, first)
	qa.ack(t, id, first)
	if qa.call(t, "read_increments", args)["text"] != verdict {
		t.Fatal("lost concurrent tail")
	}
	all := dev.call(t, "read_increments", args)
	want := first["text"].(string) + verdict
	if all["text"] != want || all["authors"].([]any)[1].(obj)["agent_id"] != reviewer {
		t.Fatal("independent delivery")
	}
	dev.ack(t, id, all)
	if dev.call(t, "read_increments", args)["text"] != "" {
		t.Fatal("unexpected redelivery")
	}
	data, _ := f.request(t, strings.TrimPrefix(link, f.base), "", "", false, 200)
	if string(data) != want {
		t.Fatal("share stale")
	}
	data, _ = f.request(t, "/account/export", formType, url.Values{"csrf": {f.csrf}}.Encode(), true, 200)
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	must(t, err)
	for _, file := range archive.File {
		r, err := file.Open()
		must(t, err)
		content, err := io.ReadAll(r)
		r.Close()
		must(t, err)
		if string(content) == want {
			return
		}
	}
	t.Fatal("export missing discussion")
}
