package acceptance

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The driver faults the first lease. No resource ID, task ID, or previous
// model output is passed to the replacement worker.
func TestLiveTaskTakeover(t *testing.T) {
	coder, auditor := liveModel(t, "codex"), liveModel(t, "claude")
	f := start(t)
	dev := f.developer(t, f.grant(t, "Developer", "read write append", f.project))
	qa := f.reviewer(t, f.grant(t, "Reviewer", "read append", f.project))
	const brief = "id,status,cents\na,captured,3410\na,captured,3410\nb,refund,217\nc,void,975\n"
	file := dev.call(t, "create_resource", obj{"filename": "ledger.txt", "content": brief})
	dev.call(t, "publish_task", obj{"resource": file["id"], "base_version": file["version"]})
	run := func(c client, m model) obj {
		lease := c.pick(t)
		snapshot := c.call(t, "read_resource", obj{"resource": lease["resource"], "version": lease["base_version"]})
		if snapshot["current_version"] != lease["base_version"] {
			t.Fatal("changed brief")
		}
		d, err := m.decide(t.Context(), "Complete if the ledger is consistent after deduplication, otherwise release.", obj{"ledger": snapshot["text"]}, "complete", "release")
		must(t, err)
		req := taskArgs(lease)
		if d.Action == "release" {
			c.call(t, "release_task", req)
			t.Fatal("unexpected release")
		}
		t.Logf("%s discovered and claimed revision %.0f, computed %d", m.cli, lease["revision"], d.Cents)
		data, err := json.Marshal(d)
		must(t, err)
		req["text"] = string(data) + "\n"
		return req
	}
	delayed := run(dev, coder)
	db, err := pgx.Connect(t.Context(), f.testDSN)
	must(t, err)
	defer db.Close(t.Context())
	tag, err := db.Exec(t.Context(), "UPDATE agent_tasks SET deadline=clock_timestamp()-interval '1 second' WHERE task_id=$1 AND deadline>clock_timestamp()", delayed["task_id"])
	must(t, err)
	if tag.RowsAffected() != 1 {
		t.Fatal("missing lease")
	}
	replacement := run(qa, auditor)
	dev.rejected(t, "complete_task", delayed)
	if qa.call(t, "complete_task", replacement)["replayed"] != false || qa.call(t, "complete_task", replacement)["replayed"] != true {
		t.Fatal("completion receipt")
	}
	page := dev.call(t, "read_increments", obj{"resource": file["id"]})
	var saved decision
	must(t, json.Unmarshal([]byte(strings.TrimPrefix(page["text"].(string), brief)), &saved))
	if saved.Cents != 3193 || saved.Action != "complete" || page["version"] != float64(2) || page["authors"].([]any)[0].(obj)["agent_id"] != qa.call(t, "agent_identity", obj{})["agent_id"] || len(qa.discover(t)) != 0 {
		t.Fatal("incorrect takeover result")
	}
}
