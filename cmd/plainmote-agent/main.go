//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"plainmote/internal/runner"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func lock(path string) (*os.File, error) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, errors.New("session already in use")
	}
	return f, nil
}

func run(ctx context.Context) error {
	login := flag.String("login", "", "authorize with a PlainMote origin and exit")
	session := flag.String("session", "", "absolute session file in a private directory")
	model := flag.String("model", "", "claude or codex (sends task briefs to this provider)")
	flag.Parse()
	if !filepath.IsAbs(*session) || flag.NArg() != 0 || (*login == "") == (*model == "") {
		return errors.New("provide -session and exactly one of -login or -model")
	}
	dir, err := os.Stat(filepath.Dir(*session))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
		return errors.New("session directory must be private (0700)")
	}
	f, err := lock(*session)
	if err != nil {
		return err
	}
	defer f.Close()
	if *login != "" {
		err = runner.Login(ctx, *login, *session, func(url string) {
			fmt.Println("Open in your local browser and select one dedicated project folder.\n" + url)
		})
		if err == nil {
			fmt.Println("Authorized.")
		}
		return err
	}
	c, err := runner.Open(*session)
	if err != nil {
		return err
	}
	handle, err := runner.Model(*model)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Waiting for project tasks.")
	return c.Run(ctx, handle)
}
