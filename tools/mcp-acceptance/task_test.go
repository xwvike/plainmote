package acceptance

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func taskArgs(task obj) obj {
	return obj{"resource": task["resource"], "task_id": task["task_id"], "revision": task["revision"], "request_id": uuid.NewString()}
}

func (c client) discover(t *testing.T) []any {
	t.Helper()
	return c.call(t, "discover_tasks", obj{})["tasks"].([]any)
}

func (c client) pick(t *testing.T) obj {
	t.Helper()
	tasks := c.discover(t)
	if len(tasks) == 0 {
		t.Fatal("no available tasks")
	}
	req := taskArgs(tasks[0].(obj))
	lease := c.call(t, "claim_task", req)
	retry := c.call(t, "claim_task", req)
	if lease["state"] != "leased" || retry["deadline"] != lease["deadline"] || lease["revision"] != retry["revision"] {
		t.Fatal("claim replay")
	}
	return lease
}

func TestProjectTasks(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Publisher", "read write share append", f.project))
	qa := f.reviewer(t, f.grant(t, "Reviewer", "read append", f.project))
	brief := dev.call(t, "create_resource", obj{"filename": "review.md", "content": "Review\n"})
	id := brief["id"]
	args := obj{"resource": id}
	link := dev.call(t, "share_resource", args)["url"].(string)
	pub := obj{"resource": id, "base_version": 1}
	qa.denied(t, "publish_task", pub, "403")
	if len(qa.discover(t)) != 0 {
		t.Fatal("implicit publish")
	}
	task := dev.call(t, "publish_task", pub)
	for _, scope := range []string{"read", "append"} {
		limited := f.reviewer(t, f.grant(t, "Limited", scope, f.project))
		limited.denied(t, "claim_task", taskArgs(task), "403")
		if scope == "append" {
			limited.denied(t, "discover_tasks", obj{}, "403")
		}
	}
	held := qa.pick(t)
	if dev.call(t, "publish_task", pub)["revision"] != held["revision"] || len(dev.discover(t)) != 0 {
		t.Fatal("republication reset active lease")
	}
	dev.rejected(t, "claim_task", taskArgs(task))
	spoof := taskArgs(held)
	spoof["agent_id"] = qa.call(t, "agent_identity", obj{})["agent_id"]
	dev.rejected(t, "renew_task", spoof)
	renewed := qa.call(t, "renew_task", taskArgs(held))
	qa.call(t, "release_task", taskArgs(renewed))
	taken := dev.pick(t)
	stale := taskArgs(renewed)
	stale["text"] = "stale"
	qa.rejected(t, "complete_task", stale)
	qa.rejected(t, "append_resource", appendArgs(id, "bypass"))
	finish := taskArgs(taken)
	finish["text"] = "approved ✅\n"
	if dev.call(t, "complete_task", finish)["replayed"] != false || dev.call(t, "complete_task", finish)["replayed"] != true {
		t.Fatal("completion replay")
	}
	qa.rejected(t, "complete_task", finish)
	if len(qa.discover(t)) != 0 {
		t.Fatal("done rediscovered")
	}
	page := qa.call(t, "read_increments", args)
	data, _ := f.request(t, strings.TrimPrefix(link, f.base), "", "", false, 200)
	if page["text"] != "Review\napproved ✅\n" || page["text"] != string(data) || page["version"] != float64(2) {
		t.Fatal("task result not delivered exactly once")
	}
	qa.ack(t, id, page)
}
