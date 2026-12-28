package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"time"

	"github.com/jackc/pgx/v5"

	"plainmote/internal/blob"
)

// Verification pages by whole resources so a directory is checked only once.
// Zero Limit means a complete scan. Stop writes and object cleanup first.
type Verification struct {
	ResourceID, After string
	Limit             int
	RequireKey        bool
}

type VerificationReport struct {
	Resources, Bodies, WithoutHash, Packs, Links int
	Bytes                                        int64
	Digest, After                                string
	More                                         bool
}

type verifier struct {
	tx     pgx.Tx
	store  Store
	d2     bool
	digest hash.Hash
	report VerificationReport
	cutoff *time.Time
}

// VerifyStorage never initializes the schema, creates reader leases or starts
// background jobs. Only PostgreSQL has a snapshot, the bucket must be static.
// Don't propagate driver or object errors that could contain credentials.
func VerifyStorage(ctx context.Context, url string, key []byte, objects blob.Store, v Verification) (VerificationReport, error) {
	var empty VerificationReport
	if v.Limit < 0 || v.ResourceID != "" && (!validUUIDs(v.ResourceID) || v.After != "" || v.Limit != 0) || v.After != "" && !validUUIDs(v.After) {
		return empty, errors.New("invalid verification scope")
	}
	cipher, err := newTokenCipher(key)
	if err != nil || objects == nil || url == "" {
		return empty, errors.New("invalid storage verification configuration")
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return empty, errors.New("cannot connect to verification database")
	}
	defer conn.Close(context.Background())
	c := verifier{store: Store{blobs: objects, cipher: cipher}, digest: sha256.New()}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err = pgx.BeginTxFunc(ctx, conn, opts, func(tx pgx.Tx) error {
		c.tx = tx
		return c.scan(ctx, v)
	})
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil {
		return empty, err
	}
	c.report.Digest = hex.EncodeToString(c.digest.Sum(nil))
	return c.report, nil
}

func (c *verifier) scan(ctx context.Context, v Verification) error {
	// A partially restored D2 schema must not silently pass as a legacy DB.
	var flat, legacyReady, allD2 bool
	if err := c.tx.QueryRow(ctx, `SELECT to_regclass('d2_branch') IS NOT NULL,
    (SELECT bool_and(to_regclass(t) IS NOT NULL) FROM unnest(ARRAY[
      'resources','resource_versions','links','inline_bodies','content_appends']) t),
    bool_or(to_regclass(t) IS NOT NULL),bool_and(to_regclass(t) IS NOT NULL)
    FROM unnest(ARRAY['d2_activation','d2_roots','d2_nodes','d2_packs','d2_segments']) t`).
		Scan(&flat, &legacyReady, &c.d2, &allD2); err != nil || !legacyReady || flat || c.d2 != allD2 {
		return errors.New("expected current main or upgraded D2 schema")
	}
	if c.d2 {
		var ok bool
		if err := c.tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM d2_activation) OR NOT EXISTS(SELECT FROM d2_roots)`).Scan(&ok); err != nil || !ok {
			return errors.New("invalid D2 activation state")
		}
	}
	after := v.After
	for {
		rows, err := c.tx.Query(ctx, `SELECT r.id FROM resources r
    WHERE ($1='' OR r.id=NULLIF($1,'')::uuid) AND ($2='' OR r.id>NULLIF($2,'')::uuid)
    AND ($3::timestamptz IS NULL OR NOT (`+expiredAnonymous("$3")+`))
    ORDER BY r.id LIMIT 128`, v.ResourceID, after, c.cutoff)
		if err != nil {
			return errors.New("cannot list resources")
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return errors.New("cannot list resources")
		}
		for _, id := range ids {
			if v.Limit > 0 && c.report.Resources == v.Limit {
				c.report.More = true
				c.report.After = after
				break
			}
			if err := c.resource(ctx, id); err != nil {
				return fmt.Errorf("resource %s: %w", id, err)
			}
			c.report.Resources++
			after = id
		}
		if c.report.More || len(ids) < 128 {
			break
		}
	}
	if v.ResourceID != "" && c.report.Resources == 0 {
		return ErrNotFound
	}
	if v.RequireKey && c.report.Links == 0 {
		return errors.New("no share tokens in scope to verify the key")
	}
	return nil
}

func (c *verifier) verifyLinks(ctx context.Context, id string) error {
	rows, err := c.tx.Query(ctx, "SELECT token_ciphertext,token_hash FROM links WHERE resource_id=$1", id)
	if err != nil {
		return errors.New("cannot query shares")
	}
	var enc []byte
	var expected string
	_, err = pgx.ForEachRow(rows, []any{&enc, &expected}, func() error {
		token, e := c.store.cipher.open(enc)
		if e != nil || hashToken(token) != expected {
			return errors.New("token mismatch")
		}
		c.report.Links++
		return nil
	})
	if err != nil {
		return errors.New("share verification failed (check token key and backup)")
	}
	return nil
}

func (c *verifier) resource(ctx context.Context, id string) error {
	if err := c.verifyLinks(ctx, id); err != nil {
		return err
	}
	var cached d2Pack
	var data []byte
	if c.d2 {
		var ok bool
		if err := c.tx.QueryRow(ctx, "SELECT d2_intact($1)", id).Scan(&ok); err != nil || !ok {
			return errors.New("invalid D2 directory or segments")
		}
		rows, err := c.tx.Query(ctx, "SELECT key,n,digest,block_hashes FROM d2_packs WHERE resource_id=$1", id)
		if err != nil {
			return errors.New("cannot query D2 packs")
		}
		var blocks []byte
		_, err = pgx.ForEachRow(rows, []any{&cached.key, &cached.size, &cached.hash, &blocks}, func() error {
			if cached.hash == "" {
				return errD2Corrupt
			}
			b, e := c.store.fetchPack(ctx, cached)
			if e != nil {
				return e
			}
			if blocks != nil && !bytes.Equal(blocks, d2BlockHashes(b)) {
				return errD2Corrupt
			}
			data = b
			c.report.Packs++
			return nil
		})
		if err != nil {
			return errors.New("missing, unreadable or damaged D2 pack or block hashes")
		}
	}
	// Keep at most one verified pack across versions. In particular a long
	// append history in one pack needs only one object download.
	var head bodyRef
	if err := c.tx.QueryRow(ctx, `SELECT version,content_key,content_size,append_bytes,content_sha256 FROM resources WHERE id=$1`, id).Scan(&head.Version, &head.Key, &head.Size, &head.Tail, &head.Hash); err != nil {
		return errors.New("cannot read current version")
	}
	var last *int
	for {
		rows, err := c.tx.Query(ctx, `SELECT version,content_key,content_size,append_bytes,content_sha256
   FROM resource_versions WHERE resource_id=$1 AND ($2::integer IS NULL OR version>$2) ORDER BY version LIMIT 128`, id, last)
		if err != nil {
			return errors.New("cannot list history")
		}
		refs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (bodyRef, error) {
			var b bodyRef
			err := row.Scan(&b.Version, &b.Key, &b.Size, &b.Tail, &b.Hash)
			return b, err
		})
		if err != nil {
			return errors.New("cannot read history")
		}
		for _, b := range refs {
			if b.Version >= head.Version {
				return errors.New("history overlaps current version")
			}
			if err := c.body(ctx, id, b, cached, data); err != nil {
				return err
			}
			last = &b.Version
		}
		if len(refs) < 128 {
			break
		}
	}
	return c.body(ctx, id, head, cached, data)
}

func (c *verifier) body(ctx context.Context, id string, b bodyRef, cached d2Pack, data []byte) error {
	h := sha256.New()
	if b.Size < 0 || b.Tail < 0 || b.Tail > b.Size || b.Version < 1 {
		return errors.New("invalid version metadata")
	}
	if d2Key(b.Key) {
		if !c.d2 || b.Size == b.Tail || b.Size > maxAppendDocument {
			return errD2Corrupt
		}
		// Use the serving reader against this transaction, without writing a lease.
		r := d2Reader{query: c.tx, d: &c.store, ctx: ctx, key: b.Key, base: b.Size - b.Tail, size: b.Size, end: b.Size, last: cached.key, cached: data}
		if n, err := io.Copy(h, &r); err != nil || n != b.Size {
			return fmt.Errorf("version %d: D2 read failed", b.Version)
		}
	} else if err := c.legacy(ctx, h, b); err != nil {
		return fmt.Errorf("version %d: %w", b.Version, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if b.Hash != "" && b.Hash != sum {
		return fmt.Errorf("version %d: SHA-256 mismatch", b.Version)
	}
	if b.Hash == "" {
		c.report.WithoutHash++
	}
	// The physical layout, keys and availability of a stored digest may change.
	fmt.Fprintf(c.digest, "%s %d %d %s\n", id, b.Version, b.Size, sum)
	c.report.Bodies++
	c.report.Bytes += b.Size
	return nil
}

// Read the exact referenced base and tail, without transient compacted-key
// redirects that could mask a missing object in a restored backup.
func (c *verifier) legacy(ctx context.Context, h hash.Hash, b bodyRef) error {
	base := b.Size - b.Tail
	switch {
	case b.Key == "":
		if b.Size != 0 {
			return errors.New("missing content key")
		}
	case inlineKey(b.Key):
		var data []byte
		if err := c.tx.QueryRow(ctx, "SELECT body FROM inline_bodies WHERE key=$1", b.Key).Scan(&data); err != nil || int64(len(data)) != base {
			return errors.New("invalid inline body")
		}
		h.Write(data)
	default:
		r, n, err := c.store.blobs.Open(ctx, b.Key)
		if err != nil {
			return errors.New("missing or unreadable object")
		}
		defer r.Close()
		if n != base {
			return errors.New("object size mismatch")
		}
		if copied, err := io.Copy(h, r); err != nil || copied != base {
			return errors.New("incomplete object")
		}
	}
	if b.Tail == 0 {
		return nil
	}
	rows, err := c.tx.Query(ctx, `SELECT start_byte,body FROM content_appends WHERE content_key=$1 AND start_byte<$2 ORDER BY start_byte`, b.Key, b.Size)
	if err != nil {
		return errTailMissing
	}
	var off int64
	var chunk []byte
	_, err = pgx.ForEachRow(rows, []any{&off, &chunk}, func() error {
		if off != base || int64(len(chunk)) > b.Size-base {
			return errTailMissing
		}
		h.Write(chunk)
		base += int64(len(chunk))
		return nil
	})
	if err != nil || base != b.Size {
		return errTailMissing
	}
	return nil
}
