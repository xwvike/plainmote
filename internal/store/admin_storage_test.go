package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestAdminStorageQuotaAndQueues(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	now := time.Now().UTC().Add(time.Second).Truncate(time.Microsecond)
	save(t, d, u, r, "new")
	_, err := d.TrashResource(ctx, u.ID, r.ID, now)
	requireD2(t, err)
	paste, _, err := d.CreateQuickShare(ctx, u.ID, "", []byte("expired"), time.Hour, now)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, "UPDATE resources SET expires_at=now()-interval '1 second' WHERE id=$1", paste.ID)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, `INSERT INTO staged_uploads(id,owner_id,purpose,resource_id,staging_key,size,created_at,expires_at,committed_at,staging_cleaned_at)
 SELECT gen_random_uuid(),$1,'resource_create',gen_random_uuid(),'private-'||n,n,$2::timestamptz-interval '1 hour',
 CASE WHEN n<3 THEN $2 ELSE $2::timestamptz+interval '1 hour' END,
 CASE WHEN n IN (1,3) THEN $2::timestamptz END,CASE WHEN n=1 THEN $2::timestamptz END FROM generate_series(1,4) n`, u.ID, now)
	requireD2(t, err)
	_, err = d.db.Exec(ctx, `INSERT INTO blob_garbage(key,since,not_before) VALUES
 ('now',now(),NULL),('ready',now(),$1),('reserved',now(),$1::timestamptz+interval '1 hour')`, now)
	requireD2(t, err)
	var actual QuotaUsage
	requireD2(t, d.withTx(ctx, func(tx pgx.Tx) error {
		_, actual, err = quotaGate(ctx, tx, u.ID, "", now)
		return err
	}))
	other, err := d.UpsertUser(ctx, "200", "other", "Other", "")
	requireD2(t, err)
	_, err = d.db.Exec(ctx, `INSERT INTO staged_uploads(id,owner_id,purpose,resource_id,staging_key,size,created_at,expires_at)
 SELECT gen_random_uuid(),$1,'resource_create',gen_random_uuid(),'other',77,now(),now()+interval '1 hour'`, other.ID)
	requireD2(t, err)
	list, _, err := d.AdminListUsers(ctx, u.Login, "", 1, 0, now)
	requireD2(t, err)
	detail, err := d.AdminGetUser(ctx, u.ID, now)
	requireD2(t, err)
	s := detail.Storage
	if len(list) != 1 || list[0].Storage != s || s.CurrentBytes != 10 || s.QuotaBytes != 3 || s.HistoryBytes != 10 || s.ReservedBytes != 4 || s.QuotaBytes+s.ReservedBytes != actual.StorageBytes {
		t.Fatalf("storage %+v, quota gate %+v", s, actual)
	}
	o, err := d.AdminOverview(ctx, now)
	requireD2(t, err)
	if o.Cleanup.ExpiredUploads != 1 || o.Cleanup.Candidates != 3 || o.Cleanup.Due != 2 || o.Anonymous.ReservedBytes != 0 {
		t.Fatalf("overview %+v", o)
	}
}

func TestAdminStoragePressureAndMaintenance(t *testing.T) {
	d, u, _ := testDatabase(t)
	d.d2 = true
	ctx := t.Context()
	oldGlobal, oldAccount := d2GlobalHotEntries, d2AccountHotEntries
	d2GlobalHotEntries, d2AccountHotEntries = 2, 2
	t.Cleanup(func() { d2GlobalHotEntries, d2AccountHotEntries = oldGlobal, oldAccount })
	read := func() AdminOverview {
		o, err := d.AdminOverview(ctx, time.Now())
		requireD2(t, err)
		return o
	}
	if o := read(); o.D2.Maintenance.LastRun != nil || o.D2.Pressure.OldestHotAt != nil {
		t.Fatal(o)
	}
	r, err := d.CreateResource(ctx, u.ID, "hot", "hot.txt", []byte("text"), "")
	requireD2(t, err)
	_, err = d.AppendResource(ctx, u.ID, r.ID, uuid.NewString(), []byte("more"), maxAppendDocument)
	if !errors.Is(err, ErrStorageBusy) {
		t.Fatal(err)
	}
	p := read().D2.Pressure
	if !p.Elevated || p.HotEntries != 1 || p.HighAccounts != 1 || p.GlobalEntries != 2 || p.Rejected != 1 || p.OldestHotAt == nil {
		t.Fatal(p)
	}
	fb := &toggleFailBlobs{memoryBlobs: d.blobs.(*memoryBlobs)}
	d.blobs = fb
	fb.failPut.Store(true)
	if _, err = d.MaintainD2(ctx); err == nil {
		t.Fatal("expected pack failure")
	}
	if o := read(); !o.D2.Maintenance.Failed || o.D2.Maintenance.LastSuccess != nil || o.D2.Pressure.Backoff != 1 {
		t.Fatal(o)
	}
	fb.failPut.Store(false)
	_, err = d.db.Exec(ctx, "DELETE FROM d2_pack_backoff")
	requireD2(t, err)
	n, err := d.MaintainD2(ctx)
	requireD2(t, err)
	_, err = d.MaintainD2(ctx)
	requireD2(t, err)
	o := read()
	m := o.D2.Maintenance
	if n != 4 || m.Failed || m.Failures != 1 || m.LastSuccess == nil || m.LastPack == nil || m.PackedFiles != 1 || m.PackedBytes != 4 || o.D2.Pressure.Elevated || o.D2.Pressure.OldestHotAt != nil || o.D2.PackCount != 1 {
		t.Fatal(o)
	}
}

func TestAdminStageRollback(t *testing.T) {
	d, u, r := testDatabase(t)
	ctx := t.Context()
	save(t, d, u, r, "version 2")
	part := sealedPart(1)
	// Change the source between admission and the post-upload lock.
	gate := func(string) error {
		save(t, d, u, r, "version 3")
		return nil
	}
	err := d.StageConversionWithGate(ctx, u.ID, r.ID, uuid.NewString(), 2, 1, true, part.Content, part.Meta, "", gate)
	if !errors.Is(err, errSealedVersions) {
		t.Fatal(err)
	}
	o, err := d.AdminOverview(ctx, time.Now())
	requireD2(t, err)
	if o.Cleanup.StageFailures != 1 || o.Cleanup.StageReleased != 1 {
		t.Fatal(o.Cleanup)
	}
}
