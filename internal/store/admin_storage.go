package store

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Keep current_bytes as the registered total for older clients. quota_bytes
// matches usageForUser, including trash, before the separate upload reservation.
// $1 is the same instant as for active plans. No per-user round trips.
const adminStorageUsage = `
CROSS JOIN LATERAL (
 SELECT COUNT(*) AS resources, COALESCE(SUM(r.content_size),0) AS current_bytes,
   COALESCE(SUM(r.content_size) FILTER (WHERE ` + unexpiredResource + `),0) AS quota_bytes,
   (SELECT COALESCE(SUM(size),0) FROM staged_uploads
    WHERE owner_id=u.id AND committed_at IS NULL AND expires_at>$1) AS reserved_bytes
 FROM resources r WHERE r.owner_id=u.id
) usage`

type AdminPressure struct {
	HotEntries     int64      `json:"hot_entries"`
	OldestHotAt    *time.Time `json:"oldest_hot_at"`
	GlobalBytes    int64      `json:"global_bytes"`
	GlobalEntries  int64      `json:"global_entries"`
	AccountBytes   int64      `json:"account_bytes"`
	AccountEntries int64      `json:"account_entries"`
	Elevated       bool       `json:"elevated"`
	// Accounts at the expedited archival threshold, not a count of blocked users.
	HighAccounts int64 `json:"high_accounts"`
	Backoff      int64 `json:"backoff"`
	Rejected     int64 `json:"rejected"`
}

type AdminCleanup struct {
	Candidates     int64 `json:"candidates"`
	Due            int64 `json:"due"`
	ExpiredUploads int64 `json:"expired_uploads"`
	StageFailures  int64 `json:"stage_failures"`
	StageReleased  int64 `json:"stage_released"`
}

type AdminMaintenance struct {
	LastRun     *time.Time `json:"last_run_at"`
	LastSuccess *time.Time `json:"last_success_at"`
	DurationMS  int64      `json:"duration_ms"`
	Failed      bool       `json:"failed"`
	Failures    int64      `json:"failures"`
	LastPack    *time.Time `json:"last_pack_at"`
	PackedFiles int        `json:"packed_files"`
	PackedBytes int64      `json:"packed_bytes"`
}

// Per-store process counters. Never retain object keys, errors or account IDs.
type storageMetrics struct {
	rejected, stageFailures, stageReleased atomic.Int64
	mu                                     sync.Mutex
	pass                                   AdminMaintenance
}

func (m *storageMetrics) finishPass(start time.Time, files int, packed int64, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	end := time.Now()
	at := end.UTC()
	p := &m.pass
	p.LastRun, p.DurationMS, p.Failed = &at, end.Sub(start).Milliseconds(), err != nil
	if err == nil {
		p.LastSuccess = &at
	} else {
		p.Failures++
	}
	// A subsequent idle pass must not hide the last successful packs.
	if packed > 0 {
		p.LastPack, p.PackedFiles, p.PackedBytes = &at, files, packed
	}
}

func (d *Store) adminStorage(ctx context.Context, now time.Time, o *AdminOverview) error {
	s, c := &o.D2, &o.Cleanup
	s.Enabled = d.d2
	p := &s.Pressure
	p.GlobalBytes, p.GlobalEntries = d2GlobalHotBytes, d2GlobalHotEntries
	p.AccountBytes, p.AccountEntries = d2AccountHotBytes, d2AccountHotEntries
	// Read the live segments and queue counts in one statement snapshot.
	// A guarded reservation is a candidate, not yet a deletion due.
	err := d.db.QueryRow(ctx, `SELECT
 (SELECT count(*) FROM resources WHERE content_key LIKE 'd2:%'),
 hot.bytes,hot.entries,hot.oldest,
 (SELECT count(*) FROM d2_hot_usage WHERE scope<>'' AND (bytes >= $2 OR entries >= $3)),
 (SELECT count(*) FROM d2_pack_backoff WHERE until_at>$1),
 packs.bytes,packs.n,(SELECT count(*) FROM d2_gc),
 (SELECT sum(pg_total_relation_size(rel::regclass)) FROM unnest(ARRAY['d2_roots','d2_nodes','d2_pack_backoff','d2_activation','d2_packs','d2_segments','d2_hot_usage','d2_readers','d2_gc','resource_versions']) rel),
 garbage.n,garbage.due,
 (SELECT count(*) FROM staged_uploads WHERE expires_at<=$1 AND staging_cleaned_at IS NULL)
 FROM (SELECT coalesce(sum(hi-lo),0) bytes,count(*) entries,min(created_at) oldest
       FROM d2_segments WHERE pack IS NULL) hot
 CROSS JOIN (SELECT coalesce(sum(n),0) bytes,count(*) n FROM d2_packs) packs
 CROSS JOIN (SELECT count(*) n,count(*) FILTER (WHERE not_before IS NULL OR not_before<=$1) due FROM blob_garbage) garbage`,
		now, p.AccountBytes/2, p.AccountEntries/2).Scan(&s.Heads, &s.HotBytes, &p.HotEntries, &p.OldestHotAt,
		&p.HighAccounts, &p.Backoff, &s.PackBytes, &s.PackCount, &s.GCPending, &s.DatabaseBytes,
		&c.Candidates, &c.Due, &c.ExpiredUploads)
	if err != nil {
		return err
	}
	p.Elevated = d2Pressured(p.HotEntries, s.HotBytes)
	p.Rejected = d.metrics.rejected.Load()
	c.StageFailures, c.StageReleased = d.metrics.stageFailures.Load(), d.metrics.stageReleased.Load()
	d.metrics.mu.Lock()
	s.Maintenance = d.metrics.pass
	d.metrics.mu.Unlock()
	return nil
}
