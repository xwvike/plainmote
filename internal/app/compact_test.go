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
