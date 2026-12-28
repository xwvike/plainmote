package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/google/uuid"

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
	if args[0] == "verify-storage" {
		return verifyStorage(args[1:], out)
	}
	if args[0] != "migrate-storage" {
		return errors.New("usage: plainmote verify-storage [--resource UUID | --after UUID --limit N] or plainmote migrate-storage --to inline|object|d2 [--resource UUID] [--after UUID/version] [--limit 100] [--apply]")
	}
	var m store.Migration
	flags := flag.NewFlagSet("migrate-storage", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.StringVar(&m.To, "to", "", "destination: inline, object or d2")
	resourceFlag(flags, &m.ResourceID)
	flags.StringVar(&m.After, "after", "", "D2 only: scan strictly after UUID/version, keep --resource for a single file")
	flags.BoolVar(&m.Apply, "apply", false, "commit one batch (default: preview only)")
	flags.IntVar(&m.Limit, "limit", 100, "maximum number of bodies (1..1000)")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || m.To == "" {
		return errors.New("specify --to inline, --to object or --to d2 and no positional arguments")
	}
	cfg, objects, err := storageConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	report, err := store.RunMigration(ctx, cfg.DatabaseURL, objects, m)
	fmt.Fprintf(out, "to=%s apply=%t batch_candidates=%d batch_bytes=%d committed=%d\n", m.To, m.Apply, report.Candidates, report.Bytes, report.Moved)
	return err
}

func resourceFlag(flags *flag.FlagSet, dst *string) {
	flags.Func("resource", "restrict to one resource UUID", func(value string) error {
		// Only omission may select every resource. An unset shell variable
		// must never turn a one-file pilot into an account-wide migration.
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || *dst != "" {
			return errors.New("specify exactly one nonzero resource UUID")
		}
		*dst = id.String()
		return nil
	})
}

func verifyStorage(args []string, out io.Writer) error {
	var v store.Verification
	flags := flag.NewFlagSet("verify-storage", flag.ContinueOnError)
	flags.SetOutput(out)
	resourceFlag(flags, &v.ResourceID)
	flags.Func("after", "start strictly after this resource UUID", func(value string) error {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || v.After != "" {
			return errors.New("specify one nonzero cursor UUID")
		}
		v.After = id.String()
		return nil
	})
	flags.IntVar(&v.Limit, "limit", 0, "maximum number of resources (0 checks all)")
	var expect string
	flags.Func("expect-sha256", "compare the content fingerprint with a trusted scan of the same scope", func(value string) error {
		b, err := hex.DecodeString(value)
		if err != nil || len(b) != sha256.Size || expect != "" {
			return errors.New("expected one SHA-256 fingerprint in hexadecimal")
		}
		expect = strings.ToLower(value)
		return nil
	})
	flags.BoolVar(&v.RequireKey, "require-key", false, "fail if no share token can establish the key")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || v.Limit < 0 || (v.ResourceID != "" && (v.After != "" || v.Limit != 0)) {
		return errors.New("expected --resource UUID or [--after UUID] [--limit N] with a nonnegative limit")
	}
	cfg, objects, err := storageConfig()
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	r, err := store.VerifyStorage(ctx, cfg.DatabaseURL, cfg.TokenKey, objects, v)
	if err != nil {
		return err
	}
	if expect != "" && r.Digest != expect {
		return errors.New("content fingerprint differs from the trusted scan")
	}
	key := "unverified"
	if r.Links > 0 {
		key = "verified"
	}
	_, err = fmt.Fprintf(out, "resources=%d bodies=%d bytes=%d without_body_hash=%d packs=%d links=%d key=%s content_sha256=%s more=%t after=%s\n", r.Resources, r.Bodies, r.Bytes, r.WithoutHash, r.Packs, r.Links, key, r.Digest, r.More, r.After)
	return err
}

func storageConfig() (config.Config, blob.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return cfg, nil, err
	}
	objects, err := blob.NewS3(blob.S3Config{Endpoint: cfg.BlobEndpoint, Bucket: cfg.BlobBucket, Region: cfg.BlobRegion, AccessKey: cfg.BlobAccessKey, SecretKey: cfg.BlobSecretKey})
	return cfg, objects, err
}
