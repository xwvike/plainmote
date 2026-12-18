package store

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"plainmote/internal/blob"
)

// Opt in explicitly. Only the local development RustFS bucket is used.
// Each run has its own PostgreSQL schema and random resource/object keys.
func localStorage(t *testing.T, inline bool) (*Store, User) {
	t.Helper()
	if os.Getenv("PLAINMOTE_TEST_RUSTFS") != "1" {
		t.Skip("requires local RustFS")
	}
	s3, err := blob.NewS3(blob.S3Config{Endpoint: "http://127.0.0.1:9000", Region: "us-east-1", Bucket: "plainmote", AccessKey: "plainmote", SecretKey: "plainmote-secret"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := OpenWithOptions(ctx, testDatabaseURL(t), bytes.Repeat([]byte{7}, 32), s3, Options{InlineText: inline})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	u, err := db.UpsertUser(ctx, "100", "load", "Load", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.DeleteAccount(ctx, u.ID); err != nil {
			t.Error(err)
		}
	})
	return db, u
}

func TestLocalStorageLoad(t *testing.T) {
	for _, size := range []int{1024, 64 << 10} {
		for _, inline := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/inline=%t", size, inline), func(t *testing.T) {
				db, u := localStorage(t, inline)
				ctx := context.Background()
				const workers = 4
				var files [workers]Resource
				data := make([]byte, size)
				rng := rand.New(rand.NewPCG(1, 2))
				for i := range data {
					data[i] = byte('a' + rng.IntN(26))
				}
				for i := range files {
					name := fmt.Sprintf("sample%d.md", i)
					r, err := db.CreateResource(ctx, u.ID, name, name, data, "")
					if err != nil || inlineKey(r.ContentKey) != inline {
						t.Fatalf("wrong placement or create failure: %v", err)
					}
					files[i] = r
				}
				for _, op := range []string{"read", "save"} {
					const rounds = 50
					var timings [workers * rounds]time.Duration
					var wg sync.WaitGroup
					start := time.Now()
					for i, r := range files {
						wg.Go(func() {
							body := bytes.Clone(data)
							for j := range rounds {
								before := time.Now()
								if op == "read" {
									current, err := db.ResourceForOwner(ctx, u.ID, r.ID)
									if err != nil {
										t.Error(err)
										return
									}
									got, err := db.ReadContent(ctx, current)
									if err != nil || !bytes.Equal(got, data) {
										t.Errorf("read mismatch: %v", err)
										return
									}
								} else {
									body[0] = byte('A' + j%26)
									result, err := db.SaveResource(ctx, u.ID, r.ID, ResourceEdit{Name: r.Name, Filename: r.Filename, Content: body, BaseVersion: j + 1})
									if err != nil || result.Version != j+2 {
										t.Errorf("save v%d: %v", result.Version, err)
										return
									}
								}
								timings[i*rounds+j] = time.Since(before)
							}
						})
					}
					wg.Wait()
					elapsed := time.Since(start)
					if t.Failed() {
						return
					}
					slices.Sort(timings[:])
					t.Logf("%s n=%d ops/s=%.1f p50=%v p95=%v", op, len(timings), float64(len(timings))/elapsed.Seconds(), timings[len(timings)/2-1], timings[len(timings)*95/100-1])
				}
				for _, r := range files {
					current, got := readCurrent(t, db, u, r.ID)
					if current.Version != 51 || len(got) != size || got[0] != 'X' || got[1:] != string(data[1:]) {
						t.Fatal("final content mismatch")
					}
				}
				var footprint int64
				if err := db.db.QueryRow(ctx, "SELECT pg_total_relation_size('inline_bodies')").Scan(&footprint); err != nil {
					t.Fatal(err)
				}
				t.Logf("inline_bodies including indexes and TOAST: %d bytes", footprint)
			})
		}
	}
}
