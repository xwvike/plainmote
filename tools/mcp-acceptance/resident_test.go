//go:build darwin || linux

package acceptance

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"plainmote/internal/runner"
)

type probeTransport struct{ http.RoundTripper }

func (p probeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	req.Header.Set("X-Test-Probe", "1")
	return p.RoundTripper.RoundTrip(req)
}

type resident struct {
	model string
	cmd   *exec.Cmd
	done  chan struct{}
	api   client
}

func launchResident(t *testing.T, f *fixture, binary, model string) (string, resident) {
	t.Helper()
	path := runnerSession(t, f)
	raw, err := os.ReadFile(path)
	must(t, err)
	var session runner.Session
	must(t, json.Unmarshal(raw, &session))
	api := f.sdkClient(t, credentials{Access: session.Access}, probeTransport{localHTTP.Transport})
	who := api.call(t, "agent_identity", obj{})
	if who["folder_id"] != f.project || who["scope"] != "read append" {
		t.Fatal("unexpected grant")
	}
	api.rejected(t, "read_resource", obj{"resource": f.private})
	cmd := exec.CommandContext(t.Context(), binary, "-session", path, "-model", model)
	cmd.Stderr = os.Stderr
	// Keep any crash leftovers inside this test's private directory.
	cmd.Env = append(os.Environ(), "TMPDIR="+t.TempDir())
	must(t, cmd.Start())
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		select {
		case <-done:
			return
		default:
		}
		cmd.Process.Kill()
		<-done
	})
	return who["agent_id"].(string), resident{model, cmd, done, api}
}

func TestLiveResidentFailover(t *testing.T) {
	if os.Getenv("PLAINMOTE_LIVE_FAILOVER") != "1" {
		t.Skip("requires both signed-in model CLIs and a full lease interval")
	}
	binary := filepath.Join(t.TempDir(), "plainmote-agent")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/plainmote-agent")
	build.Dir = "../.."
	must(t, build.Run())
	gate := newGate()
	// Keep independent SDK probes outside the fault injection path.
	f := startWithHandler(t, func(next http.Handler) http.Handler {
		wrapped := gate.wrap(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Probe") == "1" {
				next.ServeHTTP(w, r)
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	})
	release := context.AfterFunc(t.Context(), func() { close(gate.unblock) })
	defer func() {
		if release() {
			close(gate.unblock)
		}
	}()
	db, err := pgx.Connect(t.Context(), f.testDSN)
	must(t, err)
	defer db.Close(context.Background())
	_, err = db.Exec(t.Context(), "SET default_transaction_read_only=on")
	must(t, err)
	dev := f.developer(t, f.grant(t, "Publisher", "read write share append", f.project))
	workers := map[string]resident{}
	for _, name := range []string{"codex", "claude"} {
		before := f.polls.Load()
		id, w := launchResident(t, f, binary, name)
		workers[id] = w
		until := time.Now().Add(5 * time.Second)
		for f.polls.Load() == before {
			if time.Now().After(until) {
				t.Fatal("no discovery", name)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if len(workers) != 2 {
		t.Fatal("shared identity")
	}
	const brief = "Reconcile these ledger events in cents. Count each unique event ID once, ignore voids and subtract refunds. Reply with only four decimal digits.\nid,status,cents\na,captured,3410\na,captured,3410\nb,refund,217\nc,void,975\n"
	file := dev.call(t, "create_resource", obj{"filename": "ledger.txt", "content": brief, "tags": []string{"audit"}})
	ref := obj{"resource": file["id"]}
	link := dev.call(t, "share_resource", ref)["url"].(string)
	task := dev.call(t, "publish_task", obj{"resource": file["id"], "base_version": 1})
	var first obj
	select {
	case first = <-gate.first:
	case <-time.After(110 * time.Second):
		t.Fatal("no model submission")
	}
	var holder, instance string
	var deadline, now time.Time
	must(t, db.QueryRow(t.Context(), `SELECT holder::text,instance::text,deadline,clock_timestamp() FROM agent_tasks WHERE task_id=$1 AND revision=2 AND NOT done`, task["task_id"]).Scan(&holder, &instance, &deadline, &now))
	failed, ok := workers[holder]
	if !ok || first["instance_id"] != instance || first["task_id"] != task["task_id"] || first["revision"] != float64(2) || strings.TrimSpace(first["text"].(string)) != "3193" {
		t.Fatal("invalid first computation")
	}
	must(t, failed.cmd.Process.Kill())
	<-failed.done
	if failed.cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatal("not a hard crash")
	}
	delete(workers, holder)
	var survivor resident
	var remaining string
	for id, w := range workers {
		remaining, survivor = id, w
	}
	t.Logf("%s computed 3193, killed before commit; %s still polling; %.1fs left", failed.model, survivor.model, deadline.Sub(now).Seconds())
	if len(dev.discover(t)) != 0 || dev.call(t, "read_resource", ref)["version"] != float64(1) {
		t.Fatal("premature release or write")
	}
	survivor.api.rejected(t, "complete_task", first)
	polls := f.polls.Load()
	timeout := time.After(time.Until(deadline) + 150*time.Second)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	var result completion
wait:
	for {
		select {
		case <-survivor.done:
			t.Fatal("survivor exited")
		case <-timeout:
			t.Fatal("takeover timeout")
		case <-tick.C:
			var stable bool
			must(t, db.QueryRow(t.Context(), `SELECT clock_timestamp(),(deadline=$2 AND holder=$3 AND revision=2 AND NOT done) FROM agent_tasks WHERE task_id=$1`, task["task_id"], deadline, holder).Scan(&now, &stable))
			if now.Before(deadline) && (!stable || f.polls.Load() == polls) {
				t.Fatal("lost lease isolation or stalled discovery")
			}
			polls = f.polls.Load()
			t.Logf("database seconds to expiry %.1f, discovery requests %d", deadline.Sub(now).Seconds(), polls)
		case result = <-gate.results:
			break wait
		}
	}
	var committed time.Time
	must(t, db.QueryRow(t.Context(), `SELECT r.version_at FROM resources r JOIN agent_tasks a ON a.resource_id=r.id WHERE a.task_id=$1 AND a.holder=$2 AND a.instance=$3 AND a.revision=4 AND a.done AND r.version=2`, task["task_id"], remaining, result.args["instance_id"]).Scan(&committed))
	if committed.Before(deadline) || result.replayed || result.version != 2 || result.args["revision"] != float64(3) || result.args["task_id"] != first["task_id"] || result.args["request_id"] == first["request_id"] {
		t.Fatal("incorrect takeover")
	}
	t.Logf("%s completed %.1fs after expiry; first response suppressed", survivor.model, committed.Sub(deadline).Seconds())
	select {
	case retry := <-gate.results:
		if !retry.replayed || retry.version != 2 || !reflect.DeepEqual(result.args, retry.args) {
			t.Fatal("non-idempotent retry")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no retry")
	}
	failed.api.rejected(t, "complete_task", first)
	page := dev.call(t, "read_increments", ref)
	authors := page["authors"].([]any)
	want := brief + "\n3193\n"
	if page["text"] != want || len(authors) != 1 || authors[0].(obj)["agent_id"] != remaining || len(dev.discover(t)) != 0 {
		t.Fatal("duplicate or misattributed result")
	}
	dev.ack(t, file["id"], page)
	if dev.call(t, "read_increments", ref)["text"] != "" || dev.call(t, "list_resources", obj{"tag": "audit"})["total"] != float64(1) {
		t.Fatal("cursor or tag")
	}
	data, _ := f.request(t, strings.TrimPrefix(link, f.base), "", "", false, 200)
	if string(data) != want {
		t.Fatal("stale share")
	}
	must(t, survivor.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case <-survivor.done:
		if !survivor.cmd.ProcessState.Success() {
			t.Fatal("shutdown failed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown timeout")
	}
}
