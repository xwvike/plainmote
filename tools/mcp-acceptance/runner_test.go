package acceptance

import (
	"context"
	"io"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"plainmote/internal/runner"
)

func loginRunner(t *testing.T, f *fixture) *runner.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session")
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
	c, err := runner.Open(path)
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
