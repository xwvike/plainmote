package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/google/uuid"
)

func Login(ctx context.Context, origin, path string, show func(string)) error {
	if !validOrigin(origin) {
		return errors.New("expected an HTTPS origin without path")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return errors.New("choose a new session file")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	redirect := "http://" + ln.Addr().String() + "/callback"
	c := &Client{path: path, instance: uuid.NewString(), session: Session{Origin: origin}}
	reg, _ := json.Marshal(object{"client_name": "PlainMote Agent", "redirect_uris": []string{redirect}, "token_endpoint_auth_method": "none"})
	var client struct {
		ID string `json:"client_id"`
	}
	if err = c.post(ctx, "/oauth/register", "application/json", bytes.NewReader(reg), "", &client); err != nil || client.ID == "" {
		return errors.New("registration failed")
	}
	c.session.Client = client.ID
	verifier, state := rand.Text()+rand.Text(), rand.Text()
	hash := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {client.ID}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {"read append"}, "state": {state}, "resource": {origin + "/mcp"}, "code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}}
	code := make(chan string, 1)
	srv := &http.Server{ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, MaxHeaderBytes: 8192, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := r.URL.Query()
		if r.Method != "GET" || r.Host != ln.Addr().String() || r.URL.Path != "/callback" || v.Get("state") != state || v.Get("iss") != origin {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Write([]byte("Return to the agent terminal."))
		select {
		case code <- v.Get("code"):
		default:
		}
	})}
	go srv.Serve(ln)
	defer srv.Close()
	show(origin + "/oauth/authorize?" + q.Encode())
	select {
	case <-ctx.Done():
		return ctx.Err()
	case value := <-code:
		if value == "" {
			return ErrAuth
		}
		if err = c.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "code_verifier": {verifier}, "code": {value}}); err != nil {
			return err
		}
	}
	if err = c.verify(ctx); err != nil {
		return err
	}
	return c.save()
}
