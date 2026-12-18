package store

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Use an otherwise idle development cluster: WAL positions are cluster-wide.
func TestLocalAppendLoad(t *testing.T) {
	if os.Getenv("PLAINMOTE_APPEND_LOAD") != "1" {
		t.Skip("opt in on local development stack")
	}
	for _, size := range []int{64, 1024, 8192} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			db, u := localStorage(t, false)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			r, err := db.CreateResource(ctx, u.ID, "log", "log.md", []byte("base\n"), "")
			if err != nil {
				t.Fatal(err)
			}
			p, err := db.ReadIncrement(ctx, u.ID, r.ID, "", 4096)
			if err != nil {
				t.Fatal(err)
			}
			// Fail on any object call during append, catch-up or idle polling.
			objects := db.blobs
			db.blobs = nil
			defer func() { db.blobs = objects }()
			const workers = 4
			n := min(1024, (2<<20)/size)
			data := make([]byte, n*size)
			rng := rand.New(rand.NewPCG(1, 2))
			for i := range data {
				data[i] = byte('a' + rng.IntN(26))
			}
			var lsn string
			if err := db.db.QueryRow(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&lsn); err != nil {
				t.Fatal(err)
			}
			slots := make([]int, n)
			timings := make([]time.Duration, n)
			var wg sync.WaitGroup
			start := time.Now()
			for w := range workers {
				wg.Go(func() {
					for i := w; i < n; i += workers {
						before := time.Now()
						a, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), data[i*size:(i+1)*size], maxAppendDocument)
						timings[i] = time.Since(before)
						if err != nil || a.Replayed || a.End != r.ContentSize+int64((a.Version-1)*size) {
							t.Errorf("append %+v %v", a, err)
							return
						}
						slots[i] = a.Version - 2
					}
				})
			}
			wg.Wait()
			elapsed := time.Since(start)
			if t.Failed() {
				return
			}
			var wal, tails, receipts int64
			if err := db.db.QueryRow(ctx, "SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$1)::bigint, pg_total_relation_size('content_appends'),pg_total_relation_size('append_receipts')", lsn).Scan(&wal, &tails, &receipts); err != nil {
				t.Fatal(err)
			}
			slices.Sort(timings)
			t.Logf("n=%d append/s=%.1f p50=%v p95=%v WAL=%d tail=%d receipts=%d", n, float64(n)/elapsed.Seconds(), timings[n/2-1], timings[n*95/100-1], wal, tails, receipts)
			want := make([]byte, len(data))
			for i, slot := range slots {
				copy(want[slot*size:], data[i*size:(i+1)*size])
			}
			for _, mode := range []string{"catch-up", "idle"} {
				var samples []time.Duration
				offset := 0
				for {
					before := time.Now()
					next, err := db.ReadIncrement(ctx, u.ID, r.ID, p.Cursor, 4096)
					samples = append(samples, time.Since(before))
					if err != nil || next.Version != n+1 {
						t.Fatal(next.Version, err)
					}
					if mode == "idle" {
						if next.Text != "" || next.More || next.Cursor != p.Cursor {
							t.Fatal("idle cursor changed")
						}
						if len(samples) == 200 {
							break
						}
						continue
					}
					if len(next.Text) == 0 || !bytes.HasPrefix(want[offset:], []byte(next.Text)) {
						t.Fatal("stream differs")
					}
					offset += len(next.Text)
					p = next
					if !p.More {
						if offset != len(want) {
							t.Fatal("short stream")
						}
						break
					}
				}
				slices.Sort(samples)
				t.Logf("%s n=%d p95=%v", mode, len(samples), samples[len(samples)*95/100-1])
			}
			db.blobs = objects
			ageTail(t, db, r, "6 minutes")
			var before, after runtime.MemStats
			if err := db.db.QueryRow(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&lsn); err != nil {
				t.Fatal(err)
			}
			runtime.ReadMemStats(&before)
			start = time.Now()
			sweep(t, db, int64(len(data)))
			elapsed = time.Since(start)
			runtime.ReadMemStats(&after)
			if err := db.db.QueryRow(ctx, "SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$1)::bigint", lsn).Scan(&wal); err != nil {
				t.Fatal(err)
			}
			t.Logf("merge=%v WAL=%d allocated=%d", elapsed, wal, after.TotalAlloc-before.TotalAlloc)
			if next, err := db.ReadIncrement(ctx, u.ID, r.ID, p.Cursor, 4096); err != nil || next.Text != "" || next.Cursor != p.Cursor {
				t.Fatal("lost cursor", err)
			}
			if _, err := db.Prune(ctx, 0, time.Now().Add(3*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if head, got := readCurrent(t, db, u, r.ID); head.Version != n+1 || got != "base\n"+string(want) {
				t.Fatal("full read differs")
			}
		})
	}
}

// Exercise the worst permitted rewrite with most bytes already in S3.
func TestLocalAppendLargeBase(t *testing.T) {
	if os.Getenv("PLAINMOTE_APPEND_LOAD") != "1" {
		t.Skip("opt in on local development stack")
	}
	db, u := localStorage(t, false)
	ctx := context.Background()
	const tail = 256 << 10
	base := bytes.Repeat([]byte("a"), maxAppendDocument-tail)
	r, err := db.CreateResource(ctx, u.ID, "log", "log.md", base, "")
	if err != nil {
		t.Fatal(err)
	}
	chunk := bytes.Repeat([]byte("b"), MaxAppendBytes)
	for range tail / MaxAppendBytes {
		if _, err := db.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), chunk, maxAppendDocument); err != nil {
			t.Fatal(err)
		}
	}
	ageTail(t, db, r, "6 minutes")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	sweep(t, db, tail)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)
	t.Logf("10 MiB merge=%v allocated=%d", elapsed, after.TotalAlloc-before.TotalAlloc)
	if _, err := db.Prune(ctx, 0, time.Now().Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	head, got := readCurrent(t, db, u, r.ID)
	if head.AppendBytes != 0 || got != string(base)+string(bytes.Repeat(chunk, tail/MaxAppendBytes)) {
		t.Fatal("large merge differs")
	}
}
