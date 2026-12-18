package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

var ErrResync = errors.New("invalid or stale cursor, restart from the beginning")

type ContentPage struct {
	Text    string `json:"text"`
	Cursor  string `json:"cursor"`
	Version int    `json:"version"`
	More    bool   `json:"more"`
}

// Keep offsets opaque and bound to this resource generation. Possession of a
// cursor never grants access. The server keeps no per-reader session state.
func (d *Store) ReadIncrement(ctx context.Context, owner, id, cursor string, limit int) (ContentPage, error) {
	if !validUUIDs(owner, id) || owner == AnonymousUserID {
		return ContentPage{}, ErrNotFound
	}
	if limit < utf8.UTFMax || limit > MaxAppendBytes {
		return ContentPage{}, refusal("limit must be 4..65536 bytes")
	}
	var generation string
	head, err := scanResource(d.db.QueryRow(ctx, `
 SELECT `+resourceColumns+`,r.read_generation::text FROM resources r JOIN users u ON r.owner_id=u.id
 WHERE r.id=$1 AND r.owner_id=$2 AND r.deleted_at IS NULL AND r.taken_down_at IS NULL AND u.suspended_at IS NULL`, id, owner), &generation)
	if err != nil {
		return ContentPage{}, translateNotFound(err)
	}
	if head.QuickShare() || head.Sealed() || head.ContentEncoding != defaultTextEncoding || !head.Editable() {
		return ContentPage{}, ErrNotAppendable
	}
	prefix := "tail:" + head.ID + ":" + generation + ":"
	var start int64
	if cursor != "" {
		if len(cursor) > 256 {
			return ContentPage{}, ErrResync
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
		if err != nil {
			return ContentPage{}, ErrResync
		}
		plain, err := d.cipher.open(raw)
		if err != nil || !strings.HasPrefix(plain, prefix) {
			return ContentPage{}, ErrResync
		}
		start, err = strconv.ParseInt(plain[len(prefix):], 10, 64)
		if err != nil || start < 0 || start > head.ContentSize {
			return ContentPage{}, ErrResync
		}
		if start == head.ContentSize {
			return ContentPage{Cursor: cursor, Version: head.Version}, nil
		}
	}
	return d.incrementPage(ctx, head, start, limit, prefix)
}

func (d *Store) incrementPage(ctx context.Context, head Resource, start int64, limit int, prefix string) (ContentPage, error) {
	var err error
	end := min(head.ContentSize, start+int64(limit))
	var data []byte
	if end > start {
		rc, _, err := d.OpenContentRange(ctx, head, start, end-1)
		if err != nil {
			return ContentPage{}, err
		}
		defer rc.Close()
		data, err = io.ReadAll(io.LimitReader(rc, end-start+1))
		if err != nil {
			return ContentPage{}, err
		}
		if int64(len(data)) != end-start {
			return ContentPage{}, io.ErrUnexpectedEOF
		}
		if end < head.ContentSize {
			// Trim only a partial final rune. Never skip unread bytes.
			i := len(data) - 1
			for i > 0 && !utf8.RuneStart(data[i]) {
				i--
			}
			if !utf8.FullRune(data[i:]) {
				data = data[:i]
			}
		}
		if !utf8.Valid(data) || len(data) == 0 {
			return ContentPage{}, ErrNotAppendable
		}
	}
	next := start + int64(len(data))
	if prefix == "" {
		return ContentPage{Text: string(data), Version: head.Version, More: next < head.ContentSize}, nil
	}
	raw, err := d.cipher.seal(fmt.Sprintf("%s%d", prefix, next))
	if err != nil {
		return ContentPage{}, err
	}
	return ContentPage{Text: string(data), Cursor: base64.RawURLEncoding.EncodeToString(raw), Version: head.Version, More: next < head.ContentSize}, nil
}
