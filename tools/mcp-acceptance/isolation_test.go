package acceptance

import (
	"net/url"
	"strings"
	"testing"
)

// The Node bridge preserves the SDK's HTTP status, without error bodies.
func (c client) denied(t *testing.T, name string, args obj, status string) {
	t.Helper()
	data, _, err := c(t.Context(), name, args)
	if err == nil || !strings.HasSuffix(err.Error(), ":"+status) || data != nil {
		t.Fatalf("%s expected %s, got %v", name, status, err)
	}
}

func TestProjectIsolation(t *testing.T) {
	f := start(t)
	ctx := t.Context()
	sub, err := f.db.CreateFolder(ctx, f.user.ID, f.project, "review")
	must(t, err)
	_, err = f.db.SetResourceTags(ctx, f.user.ID, f.private, []string{"secret"})
	must(t, err)
	dev := f.developer(t, f.grant(t, "Developer", "read write share append", f.project))
	review := f.grant(t, "Reviewer", "read append", sub.ID)
	qa := f.reviewer(t, review)
	id := dev.call(t, "create_resource", obj{"filename": "private.txt", "content": "inside"})["id"].(string)
	args := obj{"resource": id}
	for _, c := range []client{dev, qa} {
		for _, ref := range []string{f.private, f.private[:9], f.base + "/resources/" + f.private} {
			c.rejected(t, "read_resource", obj{"resource": ref})
		}
		c.rejected(t, "append_resource", appendArgs(f.private, "oops"))
		if len(c.call(t, "list_tags", obj{})["tags"].([]any)) != 0 || c.call(t, "list_resources", obj{"tag": "secret"})["total"] != float64(0) {
			t.Fatal("private metadata visible")
		}
	}
	qa.rejected(t, "read_resource", args)
	must(t, f.db.MoveResource(ctx, f.user.ID, id, sub.ID))
	if qa.call(t, "read_resource", obj{"resource": "private.txt"})["text"] != "inside" {
		t.Fatal("name crossed boundary")
	}
	for tool, in := range map[string]obj{"update_resource": {"resource": id, "base_version": 1, "content": "oops"}, "delete_resource": args, "share_resource": args, "create_resource": {"filename": "oops.txt", "content": "oops"}} {
		qa.denied(t, tool, in, "403")
	}
	req := appendArgs(id, "ok")
	qa.call(t, "append_resource", req)
	page := qa.call(t, "read_increments", args)
	ack := obj{"resource": id, "ack": page["ack"]}
	dev.rejected(t, "ack_increments", ack)
	must(t, f.db.MoveResource(ctx, f.user.ID, id, f.project))
	qa.rejected(t, "ack_increments", ack)
	qa.rejected(t, "append_resource", req)
	qa.rejected(t, "read_increments", args)
	qa.rejected(t, "read_resource", args)
	if qa.call(t, "list_resources", obj{})["total"] != float64(0) {
		t.Fatal("moved file visible")
	}
	must(t, f.db.MoveResource(ctx, f.user.ID, id, sub.ID))
	qa.call(t, "read_resource", args)
	f.request(t, "/oauth/revoke", formType, url.Values{"client_id": {review.Client}, "token": {review.Refresh}}.Encode(), false, 200)
	qa.denied(t, "append_resource", appendArgs(id, "oops"), "401")
	if dev.call(t, "read_resource", args)["text"] != "insideok" {
		t.Fatal("wrong contents after revoke")
	}
}

func TestAppendOnly(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Developer", "read write", f.project))
	qa := f.reviewer(t, f.grant(t, "Reporter", "append", f.project))
	id := dev.call(t, "create_resource", obj{"filename": "log.txt", "content": "base"})["id"]
	args := obj{"resource": id}
	qa.denied(t, "read_resource", args, "403")
	qa.denied(t, "read_increments", args, "403")
	qa.denied(t, "list_resources", obj{}, "403")
	spoof := appendArgs(id, "spoof")
	spoof["agent_id"] = dev.call(t, "agent_identity", obj{})["agent_id"]
	qa.rejected(t, "append_resource", spoof)
	qa.call(t, "append_resource", appendArgs(id, "ok"))
	if dev.call(t, "read_resource", args)["text"] != "baseok" {
		t.Fatal("unexpected append")
	}
}
