package acceptance

import (
	"context"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"plainmote/internal/runner"
)

func runnerSession(t *testing.T, f *fixture) string {
	t.Helper()
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0700))
	path := filepath.Join(dir, "session")
	err := runner.Login(t.Context(), f.base, path, func(link string) {
		u, err := url.Parse(link)
		must(t, err)
		q := u.Query()
		q.Set("project", f.project)
		q.Set("decision", "allow")
		q.Set("csrf", f.csrf)
		_, res := f.request(t, "/oauth/authorize", formType, q.Encode(), true, 303)
		location, err := res.Location()
		must(t, err)
		if location.Hostname() != "127.0.0.1" {
			t.Fatal("bad callback")
		}
		response, err := localHTTP.Get(location.String())
		if err != nil {
			t.Fatal("callback failed")
		}
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if response.StatusCode != 200 {
			t.Fatal("callback refused")
		}
	})
	must(t, err)
	return path
}

func loginRunner(t *testing.T, f *fixture) *runner.Client {
	c, err := runner.Open(runnerSession(t, f))
	must(t, err)
	return c
}

func TestRunnerLogin(t *testing.T) {
	loginRunner(t, start(t))
}

func TestRunnerWake(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Publisher", "read write append", f.project))
	first, second := loginRunner(t, f), loginRunner(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := make(chan string, 4)
	done := make(chan error, 2)
	for _, c := range []*runner.Client{first, second} {
		go func() {
			done <- c.Run(ctx, func(ctx context.Context, brief string) (string, error) {
				calls <- brief
				return "done\n", nil
			})
		}()
	}
	for _, name := range []string{"a", "b"} {
		file := dev.call(t, "create_resource", obj{"filename": name + ".txt", "content": name + "\n"})
		time.Sleep(300 * time.Millisecond)
		select {
		case <-calls:
			t.Fatal("idle invocation")
		default:
		}
		dev.call(t, "publish_task", obj{"resource": file["id"], "base_version": 1})
		select {
		case got := <-calls:
			if got != name+"\n" {
				t.Fatal("duplicate or wrong task")
			}
		case err := <-done:
			t.Fatal(err)
		case <-time.After(4 * time.Second):
			t.Fatal("worker did not wake")
		}
		for i := 0; ; i++ {
			current := dev.call(t, "read_resource", obj{"resource": file["id"]})
			if current["text"] == name+"\ndone\n" && current["version"] == float64(2) {
				break
			}
			if i >= 20 {
				t.Fatal("no result")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	cancel()
	for range 2 {
		if err := <-done; err != context.Canceled {
			t.Fatal(err)
		}
	}
	if len(calls) != 0 {
		t.Fatal("extra model invocation")
	}
}

func TestLiveRunner(t *testing.T) {
	if os.Getenv("PLAINMOTE_LIVE_AGENTS") != "1" {
		t.Skip("live model usage requires explicit opt-in")
	}
	binary := filepath.Join(t.TempDir(), "plainmote-agent")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/plainmote-agent")
	build.Dir = "../.."
	must(t, build.Run())
	for _, model := range []string{"codex", "claude"} {
		t.Run(model, func(t *testing.T) {
			f := start(t)
			dev := f.developer(t, f.grant(t, "Publisher", "read write append", f.project))
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, "-session", runnerSession(t, f), "-model", model)
			cmd.Stderr = os.Stderr
			must(t, cmd.Start())
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			const brief = "Compute 1842 plus 789. Reply with the four decimal digits only.\n"
			file := dev.call(t, "create_resource", obj{"filename": "math.txt", "content": brief})
			time.Sleep(500 * time.Millisecond)
			dev.call(t, "publish_task", obj{"resource": file["id"], "base_version": 1})
			for {
				select {
				case err := <-done:
					t.Fatalf("premature exit: %v", err)
				case <-time.After(2 * time.Second):
					page := dev.call(t, "read_resource", obj{"resource": file["id"]})
					if page["version"] == float64(1) {
						continue
					}
					if page["version"] != float64(2) || strings.TrimSpace(strings.TrimPrefix(page["text"].(string), brief)) != "2631" {
						t.Fatal("incorrect live answer")
					}
					must(t, cmd.Process.Signal(syscall.SIGTERM))
					select {
					case err := <-done:
						must(t, err)
					case <-time.After(8 * time.Second):
						t.Fatal("shutdown timeout")
					}
					return
				}
			}
		})
	}
}

func TestRunnerShutdownRelease(t *testing.T) {
	f := start(t)
	dev := f.developer(t, f.grant(t, "Publisher", "read write append", f.project))
	c := loginRunner(t, f)
	file := dev.call(t, "create_resource", obj{"filename": "stop.txt", "content": "stop\n"})
	dev.call(t, "publish_task", obj{"resource": file["id"], "base_version": 1})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- c.Run(ctx, func(ctx context.Context, _ string) (string, error) {
			close(started)
			<-ctx.Done()
			return "late answer", nil
		})
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no claim")
	}
	if len(dev.discover(t)) != 0 {
		t.Fatal("unclaimed")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("shutdown timeout")
	}
	if len(dev.discover(t)) != 1 || dev.call(t, "read_resource", obj{"resource": file["id"]})["version"] != float64(1) {
		t.Fatal("task was not returned intact")
	}
	dev.pick(t)
}

// Hold an authenticated long poll against the real web handler while
// measuring the standalone process. A stub would leave evidence if spawned.
func TestRunnerIdle(t *testing.T) {
	if os.Getenv("PLAINMOTE_MEASURE_IDLE") != "1" {
		t.Skip("optional local process measurement")
	}
	f := start(t)
	dir := t.TempDir()
	binary := filepath.Join(dir, "plainmote-agent")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/plainmote-agent")
	build.Dir = "../.."
	must(t, build.Run())
	marker := filepath.Join(dir, "spawned")
	must(t, os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\ntouch \""+marker+"\"\n"), 0700))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "-session", runnerSession(t, f), "-model", "claude")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	must(t, cmd.Start())
	for range 3 {
		time.Sleep(6 * time.Second)
		data, err := exec.CommandContext(ctx, "ps", "-o", "rss=", "-p", strconv.Itoa(cmd.Process.Pid)).Output()
		must(t, err)
		t.Logf("worker RSS %s KiB", strings.TrimSpace(string(data)))
	}
	must(t, cmd.Process.Signal(syscall.SIGTERM))
	must(t, cmd.Wait())
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("model started on idle")
	}
	n := f.polls.Load()
	t.Logf("discovery calls in 18 seconds: %d", n)
	if n < 2 || n > 4 {
		t.Fatal("unexpected poll rate")
	}
}
