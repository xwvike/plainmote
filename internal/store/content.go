package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"plainmote/internal/blob"
)

const (
	inlinePrefix   = "pg:"
	maxInlineBytes = 64 << 10
)

func inlineKey(key string) bool { return strings.HasPrefix(key, inlinePrefix) }

// Object uploads precede the account lock. Inline writes are deferred until
// the transaction publishing the key, so rollback needs no separate cleanup.
func (d *Store) prepareBody(ctx context.Context, id, typ, encoding string, body []byte) (string, error) {
	if d.d2 && d2Eligible(typ, encoding, body) {
		return newRoot(), nil
	}
	key := contentKey(id)
	if d.inlineText && len(body) > 0 && len(body) <= maxInlineBytes && TextLike(typ) && encoding == defaultTextEncoding && utf8.Valid(body) {
		return inlinePrefix + key, nil
	}
	if err := d.blobs.Put(ctx, key, bytes.NewReader(body), int64(len(body))); err != nil {
		return "", fmt.Errorf("store resource body: %w: %w", ErrInternal, err)
	}
	return key, nil
}

func d2Eligible(typ, encoding string, body []byte) bool {
	return len(body) > 0 && len(body) <= maxAppendDocument && TextLike(typ) && encoding == defaultTextEncoding && utf8.Valid(body)
}

func publishBody(ctx context.Context, tx pgx.Tx, owner, id, key string, body []byte) error {
	if d2Key(key) {
		return (splice{insert: body}).publish(ctx, tx, owner, id, key)
	}
	if !inlineKey(key) {
		return nil
	}
	_, err := tx.Exec(ctx, "INSERT INTO inline_bodies(key, body) VALUES ($1, $2)", key, body)
	return err
}

// Current and historical bodies use the same immutable key space. Resolve
// the key from the caller's snapshot, never by looking up the latest head.
func (d *Store) openBody(ctx context.Context, key string, span *byteSpan) (io.ReadCloser, int64, error) {
	if key == "" {
		return io.NopCloser(strings.NewReader("")), 0, nil
	}
	if inlineKey(key) {
		var body []byte
		err := d.db.QueryRow(ctx, "SELECT body FROM inline_bodies WHERE key=$1", key).Scan(&body)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, blob.ErrNotFound
		}
		if err != nil {
			return nil, 0, err
		}
		if span != nil {
			if span.start < 0 || span.end < span.start || span.end >= int64(len(body)) {
				return nil, 0, errors.New("invalid inline byte range")
			}
			body = body[span.start : span.end+1]
		}
		return io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	}
	if span != nil {
		return d.blobs.OpenRange(ctx, key, span.start, span.end)
	}
	return d.blobs.Open(ctx, key)
}

// Inclusive byte offsets, as in blob.Store.OpenRange.
type byteSpan struct{ start, end int64 }

func (d *Store) readBody(ctx context.Context, key string, size, tail int64) ([]byte, error) {
	reader, _, err := d.openSnapshot(ctx, key, size, tail, nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func (d *Store) OpenContent(ctx context.Context, resource Resource) (io.ReadCloser, int64, error) {
	return d.openSnapshot(ctx, resource.ContentKey, resource.ContentSize, resource.AppendBytes, nil)
}

func (d *Store) OpenContentRange(ctx context.Context, resource Resource, start, end int64) (io.ReadCloser, int64, error) {
	return d.openSnapshot(ctx, resource.ContentKey, resource.ContentSize, resource.AppendBytes, &byteSpan{start, end})
}

func (d *Store) ReadContent(ctx context.Context, resource Resource) ([]byte, error) {
	return d.readBody(ctx, resource.ContentKey, resource.ContentSize, resource.AppendBytes)
}

func (d *Store) OpenVersion(ctx context.Context, v Version) (io.ReadCloser, int64, error) {
	return d.openSnapshot(ctx, v.ContentKey, v.ContentSize, v.AppendBytes, nil)
}

func (d *Store) OpenVersionRange(ctx context.Context, v Version, start, end int64) (io.ReadCloser, int64, error) {
	return d.openSnapshot(ctx, v.ContentKey, v.ContentSize, v.AppendBytes, &byteSpan{start, end})
}

func (d *Store) ReadVersion(ctx context.Context, v Version) ([]byte, error) {
	return d.readBody(ctx, v.ContentKey, v.ContentSize, v.AppendBytes)
}
