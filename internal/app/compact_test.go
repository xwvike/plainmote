package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestCompactionSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls atomic.Int32
		go compact(ctx, func(context.Context) (int64, error) {
			if calls.Add(1) == 1 {
				return 0, errors.New("simulated failure")
			}
			return 1, nil
		})
		synctest.Wait()
		for minute, want := range []int32{0, 1, 1, 1, 1, 1, 2, 3} {
			if minute > 0 {
				time.Sleep(time.Minute)
				synctest.Wait()
			}
			if got := calls.Load(); got != want {
				t.Fatalf("minute %d: got %d calls, want %d", minute, got, want)
			}
		}
		cancel()
		synctest.Wait()
		time.Sleep(10 * time.Minute)
		if calls.Load() != 3 {
			t.Fatal("continued after cancellation")
		}
	})
}

func TestD2MaintenanceSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var calls atomic.Int32
		go maintainD2(ctx, func(context.Context) (int64, error) {
			switch calls.Add(1) {
			case 1, 2:
				// First two passes fail -> 15s, then 30s backoff.
				return 0, errors.New("transient object store outage")
			case 3, 4:
				// Recovery with backlog -> drains every 2s.
				return 1 << 20, nil
			default:
				// Idle -> returns to 1m cadence.
				return 0, nil
			}
		})
		synctest.Wait()
		// Initial wait is 1m.
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("after 1m: got %d, want 1", got)
		}
		// 1st failure backs off 15s.
		time.Sleep(14 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("at 14s backoff: got %d, want 1", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("at 15s backoff: got %d, want 2", got)
		}
		// 2nd failure backs off 30s -> call 3 succeeds with backlog.
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("at 29s backoff: got %d, want 2", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 3 {
			t.Fatalf("at 30s backoff: got %d, want 3", got)
		}
		// Active backlog drains every 2s (calls 4 and 5).
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 4 {
			t.Fatalf("busy drain +2s: got %d, want 4", got)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 5 {
			t.Fatalf("busy drain +4s: got %d, want 5", got)
		}
		// Call 5 returned 0 (idle) -> next poll waits full 1m.
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 5 {
			t.Fatalf("idle at 59s: got %d, want 5", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := calls.Load(); got != 6 {
			t.Fatalf("idle at 60s: got %d, want 6", got)
		}
		cancel()
		synctest.Wait()
		time.Sleep(10 * time.Minute)
		if calls.Load() != 6 {
			t.Fatal("continued after cancellation")
		}
	})
}
