package acceptance

import (
	"io"
	"net/url"
	"path/filepath"
	"testing"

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
