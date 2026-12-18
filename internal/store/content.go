package store

import (
	"context"
	"io"
	"strings"
)

// Current and historical bodies use the same immutable key space. Resolve
// the key from the caller's snapshot, never by looking up the latest head.
func (d *Store) openBody(ctx context.Context, key string, span *byteSpan) (io.ReadCloser, int64, error) {
	if key == "" {
		return io.NopCloser(strings.NewReader("")), 0, nil
	}
	if span != nil {
		return d.blobs.OpenRange(ctx, key, span.start, span.end)
	}
	return d.blobs.Open(ctx, key)
}

// Inclusive byte offsets, as in blob.Store.OpenRange.
type byteSpan struct{ start, end int64 }

func (d *Store) readBody(ctx context.Context, key string) ([]byte, error) {
	reader, _, err := d.openBody(ctx, key, nil)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}

func (d *Store) OpenContent(ctx context.Context, resource Resource) (io.ReadCloser, int64, error) {
	return d.openBody(ctx, resource.ContentKey, nil)
}

func (d *Store) OpenContentRange(ctx context.Context, resource Resource, start, end int64) (io.ReadCloser, int64, error) {
	return d.openBody(ctx, resource.ContentKey, &byteSpan{start, end})
}

func (d *Store) ReadContent(ctx context.Context, resource Resource) ([]byte, error) {
	return d.readBody(ctx, resource.ContentKey)
}

func (d *Store) OpenVersion(ctx context.Context, v Version) (io.ReadCloser, int64, error) {
	return d.openBody(ctx, v.ContentKey, nil)
}

func (d *Store) OpenVersionRange(ctx context.Context, v Version, start, end int64) (io.ReadCloser, int64, error) {
	return d.openBody(ctx, v.ContentKey, &byteSpan{start, end})
}

func (d *Store) ReadVersion(ctx context.Context, v Version) ([]byte, error) {
	return d.readBody(ctx, v.ContentKey)
}
