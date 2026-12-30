package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"plainmote/internal/blob"
)

var ErrNotFound = errors.New("store: not found")

type Store struct {
	db         *pgxpool.Pool
	blobs      blob.Store
	inlineText bool
	d2         bool
	cipher     *tokenCipher

	// The last prune that finished, for the operator's overview.
	pruneMu   sync.Mutex
	pruneAt   time.Time
	pruneLast PruneResult
	metrics   storageMetrics

	// Coalesced background sweeper for newly eligible blob_garbage rows
	// (e.g. retired plaintext history after sealing or superseded staging).
	gcCtx       context.Context
	gcCancel    context.CancelFunc
	gcWG        sync.WaitGroup
	gcMu        sync.Mutex
	gcWake      chan struct{}
	gcDelayed   *time.Timer
	gcNextAt    time.Time
	gcPendingAt time.Time
}

type Options struct {
	// D2 permanently activates immutable text manifests for this database.
	// False preserves the recorded activation state.
	D2 bool
	// InlineText enables new PostgreSQL writes. Existing bodies always remain readable.
	InlineText bool
}

func Open(ctx context.Context, databaseURL string, key []byte, blobs blob.Store) (*Store, error) {
	return OpenWithOptions(ctx, databaseURL, key, blobs, Options{})
}

func OpenWithOptions(ctx context.Context, databaseURL string, key []byte, blobs blob.Store, opts Options) (*Store, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errors.New("database URL must not be empty")
	}
	if blobs == nil {
		return nil, errors.New("a blob store is required")
	}
	cipher, err := newTokenCipher(key)
	if err != nil {
		return nil, err
	}
	poolConfig, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect PostgreSQL: %w", err)
	}
	store := &Store{db: pool, blobs: blobs, cipher: cipher, inlineText: opts.InlineText, d2: opts.D2}
	if err := store.initializeSchema(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	store.startGarbageSweeper()
	return store, nil
}

func (d *Store) startGarbageSweeper() {
	d.gcCtx, d.gcCancel = context.WithCancel(context.Background())
	d.gcWake = make(chan struct{}, 1)
	d.gcWG.Add(1)
	go func() {
		defer d.gcWG.Done()
		for {
			select {
			case <-d.gcCtx.Done():
				return
			case <-d.gcWake:
				sweepCtx, cancel := context.WithTimeout(d.gcCtx, 2*time.Minute)
				_, err := d.SweepGarbage(sweepCtx, time.Now().UTC())
				cancel()
				if err != nil && d.gcCtx.Err() == nil {
					fmt.Fprintf(os.Stderr, "sweep blob garbage: %v\n", err)
				}
			}
		}
	}()
}

// scheduleGarbageSweep wakes the coalesced background garbage sweeper either
// immediately (delay <= 0) or after delay (e.g. once a D2 pack grace period
// elapses). Safe to call concurrently and after Close.
func (d *Store) scheduleGarbageSweep(delay time.Duration) {
	if d.gcWake == nil || d.gcCtx == nil || d.gcCtx.Err() != nil {
		return
	}
	if delay <= 0 {
		select {
		case d.gcWake <- struct{}{}:
		default:
		}
		return
	}
	target := time.Now().Add(delay)
	d.gcMu.Lock()
	defer d.gcMu.Unlock()
	if d.gcCtx.Err() != nil {
		return
	}
	if target.After(d.gcPendingAt) {
		d.gcPendingAt = target
	}
	if d.gcDelayed != nil && !d.gcNextAt.IsZero() && !target.Before(d.gcNextAt) {
		return
	}
	if d.gcDelayed != nil {
		d.gcDelayed.Stop()
	}
	d.armGarbageTimerLocked(delay, target)
}

func (d *Store) armGarbageTimerLocked(delay time.Duration, target time.Time) {
	d.gcNextAt = target
	d.gcDelayed = time.AfterFunc(delay, func() {
		d.gcMu.Lock()
		d.gcDelayed = nil
		d.gcNextAt = time.Time{}
		now := time.Now()
		if d.gcCtx.Err() == nil && d.gcPendingAt.After(now) {
			next := d.gcPendingAt
			d.armGarbageTimerLocked(next.Sub(now), next)
		} else {
			d.gcPendingAt = time.Time{}
		}
		d.gcMu.Unlock()
		d.scheduleGarbageSweep(0)
	})
}

func (d *Store) Close() {
	if d.gcCancel != nil {
		d.gcCancel()
	}
	d.gcMu.Lock()
	if d.gcDelayed != nil {
		d.gcDelayed.Stop()
		d.gcDelayed = nil
		d.gcNextAt = time.Time{}
	}
	d.gcMu.Unlock()
	d.gcWG.Wait()
	d.db.Close()
}

func (d *Store) withTx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, d.db, fn)
}

// withTxStatus runs fn inside a transaction and distinguishes a definite
// rollback (Begin or fn returned an error, so COMMIT was never sent) from an
// uncertain commit failure (fn returned nil and tx.Commit failed, where
// PostgreSQL may still have committed the transaction before the connection
// broke).
func (d *Store) withTxStatus(ctx context.Context, fn func(pgx.Tx) error) (rolledBack bool, err error) {
	tx, err := d.db.Begin(ctx)
	if err != nil {
		return true, err
	}
	committed := false
	defer func() {
		if !committed {
			rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = tx.Rollback(rollbackCtx)
		}
	}()
	if err := fn(tx); err != nil {
		return true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	committed = true
	return false, nil
}

func translateNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func validUUIDs(values ...string) bool {
	for _, value := range values {
		if uuid.Validate(value) != nil {
			return false
		}
	}
	return true
}
