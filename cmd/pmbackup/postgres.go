package main

import (
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Give pg_dump/pg_restore exactly the same endpoint as pgx. Never put the
// password in argv or pass the service's object credentials to a child.
func postgres(ctx context.Context, dsn, program string, out io.Writer, in io.Reader, args ...string) error {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.User.Username() == "" || u.Hostname() == "" || len(u.Path) < 2 || u.Fragment != "" {
		return errors.New("expected PostgreSQL URL with user, host and database")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q) != 1 || len(q["sslmode"]) != 1 || strings.Contains(u.Host, ",") {
		return errors.New("specify a single PostgreSQL host and only sslmode in the query")
	}
	pw, _ := u.User.Password()
	u.User = url.User(u.User.Username())
	cmd := exec.CommandContext(ctx, program, append([]string{"--no-password", "--dbname=" + u.String()}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "PGPASSWORD=" + pw, "PGCONNECT_TIMEOUT=15", "HOME=" + os.Getenv("HOME")}
	cmd.Stdin, cmd.Stdout = in, out
	if err := cmd.Run(); err != nil {
		return errors.New(program + " failed: check client version, connection and permissions")
	}
	return nil
}

func dump(ctx context.Context, tx pgx.Tx, dsn string, a archive) error {
	var id string
	if err := tx.QueryRow(ctx, "SELECT pg_export_snapshot()").Scan(&id); err != nil {
		return errors.New("cannot export PostgreSQL snapshot")
	}
	if err := saveFile(a.file(entry{}), func(w io.Writer) error {
		return postgres(ctx, dsn, "pg_dump", w, nil, "--format=custom", "--no-owner", "--no-acl", "--lock-wait-timeout=10s", "--snapshot="+id)
	}); err != nil {
		return err
	}
	list := exec.CommandContext(ctx, "pg_restore", "--list", a.file(entry{}))
	list.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := list.Run(); err != nil {
		return errors.New("pg_restore cannot list archive")
	}
	return nil
}

func restoreDB(ctx context.Context, dsn string, a archive) error {
	f, err := os.Open(a.file(entry{}))
	if err != nil {
		return err
	}
	defer f.Close()
	return postgres(ctx, dsn, "pg_restore", nil, f, "--single-transaction", "--exit-on-error", "--no-owner", "--no-acl")
}
