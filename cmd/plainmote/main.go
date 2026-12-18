package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"plainmote/internal/app"
	"plainmote/internal/blob"
	"plainmote/internal/config"
	"plainmote/internal/store"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	if len(args) == 0 {
		return app.Run()
	}
	if args[0] != "migrate-storage" {
		return errors.New("usage: plainmote migrate-storage --to inline|object [--limit 100] [--apply]")
	}
	var m store.Migration
	flags := flag.NewFlagSet("migrate-storage", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.StringVar(&m.To, "to", "", "destination: inline or object")
	flags.BoolVar(&m.Apply, "apply", false, "commit one batch (default: preview only)")
	flags.IntVar(&m.Limit, "limit", 100, "maximum number of bodies (1..1000)")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || m.To == "" {
		return errors.New("specify --to inline or --to object and no positional arguments")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	objects, err := blob.NewS3(blob.S3Config{Endpoint: cfg.BlobEndpoint, Bucket: cfg.BlobBucket, Region: cfg.BlobRegion, AccessKey: cfg.BlobAccessKey, SecretKey: cfg.BlobSecretKey})
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	report, err := store.RunMigration(ctx, cfg.DatabaseURL, objects, m)
	fmt.Fprintf(out, "to=%s apply=%t batch_candidates=%d batch_bytes=%d committed=%d\n", m.To, m.Apply, report.Candidates, report.Bytes, report.Moved)
	return err
}
