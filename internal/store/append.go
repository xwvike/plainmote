package store

import (
	"context"
	"encoding/base64"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const MaxAppendBytes = 64 << 10

// Bound the memory needed by a maintenance rewrite, even on deployments
// configured for larger binary files.
const maxAppendDocument = 10 << 20

var (
	ErrAppendConflict = errors.New("idempotency key already used for different content")
	ErrAppendLimit    = errors.New("append exceeds size or record limit")
	ErrNotAppendable  = errors.New("expected an active unencrypted UTF-8 text resource")
)

type AppendResult struct {
	Version  int   `json:"version"`
	End      int64 `json:"end"`
	Replayed bool  `json:"replayed"`
}

// Authorize retries too. Only a new share append spends a link use
// and adds a header to the text.
type appendSource interface {
	authorize(context.Context, pgx.Tx) (identity string, err error)
}

// AppendResource serializes receipt lookup, byte allocation, publication and
// quota accounting under the existing user -> resource lock order. Each
// caller supplies a stable request UUID. Retries return the original revision.
func (d *Store) AppendResource(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64) (AppendResult, error) {
	return d.appendResource(ctx, owner, id, requestID, data, maxContent, nil)
}

func (d *Store) appendResource(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64, source appendSource) (AppendResult, error) {
	if !validUUIDs(owner, id) || owner == AnonymousUserID {
		return AppendResult{}, ErrNotFound
	}
	request, err := uuid.Parse(requestID)
	if err != nil || request == uuid.Nil {
		return AppendResult{}, refusal("expected a nonzero request UUID")
	}
	if len(data) > MaxAppendBytes {
		return AppendResult{}, ErrAppendLimit
	}
	if len(data) == 0 || !utf8.Valid(data) || !likelyText(string(data)) {
		return AppendResult{}, refusal("expected nonempty UTF-8 text")
	}
	// Receipts survive sealing and history deletion. Protect even short,
	// guessable messages against offline comparison with a database dump.
	digest := "receipt:" + uuid.MustParse(id).String() + ":" + request.String() + ":" + contentSHA256(data)
	var prepared bodyRef
	var verified []byte
	// Check access and replay under the usual locks before any legacy GET.
	// A second pass reauthorizes and compares the exact snapshot after I/O.
	for {
		result, err := d.tryAppend(ctx, owner, id, request, data, maxContent, source, digest, &prepared, verified)
		if !errors.Is(err, errPrepareD2) {
			return result, err
		}
		verified, err = d.checkedBody(ctx, prepared.Key, prepared)
		if err != nil {
			return AppendResult{}, err
		}
		if !utf8.Valid(verified) {
			return AppendResult{}, ErrNotAppendable
		}
	}
}

var errPrepareD2 = errors.New("verify legacy body before first D2 append")

func (d *Store) tryAppend(ctx context.Context, owner, id string, request uuid.UUID, data []byte, maxContent int64, source appendSource, digest string, prepared *bodyRef, verified []byte) (AppendResult, error) {
	var author, instance any
	var message string
	if w, ok := source.(*agentWrite); ok {
		author, instance = w.agent.access.GrantID, w.agent.Instance
	}
	var result AppendResult
	err := d.withTx(ctx, func(tx pgx.Tx) error {
		limit, usage, err := quotaGate(ctx, tx, owner, id, time.Now().UTC())
		if err != nil {
			return err
		}
		if agent, ok := source.(*agentWrite); ok {
			identity, err := agent.authorize(ctx, tx)
			if err != nil {
				return err
			}
			digest += identity
			// Preserve the exact legacy receipt for appends without a note.
			// A changed note on retry must not silently rewrite history.
			message = agent.options.Message
			if message != "" {
				digest += ":message:" + contentSHA256([]byte(message))
			}
		}
		head, err := lockContentTx(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		var active, enabled bool
		if err := tx.QueryRow(ctx, "SELECT suspended_at IS NULL,EXISTS(SELECT FROM d2_activation) FROM users WHERE id=$1", owner).Scan(&active, &enabled); err != nil {
			return err
		}
		if !active || head.TakenDown {
			return ErrNotFound
		}
		if source != nil {
			if _, isAgent := source.(*agentWrite); !isAgent {
				identity, err := source.authorize(ctx, tx)
				if err != nil {
					return err
				}
				digest += identity
			}
		}
		if head.QuickShare || head.Sealed || head.Key == "" || head.Encoding != defaultTextEncoding || !TextLike(head.Type) {
			return ErrNotAppendable
		}
		var previous string
		err = tx.QueryRow(ctx, "SELECT digest,revision,end_byte FROM append_receipts WHERE resource_id=$1 AND request_id=$2", id, request).Scan(&previous, &result.Version, &result.End)
		if err == nil {
			raw, err := base64.RawURLEncoding.DecodeString(previous)
			if err != nil {
				return err
			}
			original, err := d.cipher.open(raw)
			if err != nil {
				return err
			}
			if original != digest {
				return ErrAppendConflict
			}
			result.Replayed = true
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Existing authenticated receipts can still replay after upgrade,
		// including legacy UUID calls. Bind every new append before writing.
		if agent, ok := source.(*agentWrite); ok {
			if err := agent.pinTarget(ctx, tx, request); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		if !now.After(head.VersionAt) {
			now = head.VersionAt.Add(time.Microsecond)
		}
		if link, ok := source.(*shareWrite); ok {
			if err := link.spend(ctx, tx, head.Version+1); err != nil {
				return err
			}
			data = link.entry(data, now)
		}
		size := head.Size + int64(len(data))
		if size > maxContent || size > maxAppendDocument {
			return ErrAppendLimit
		}
		if size > limit.StorageBytes-usage.StorageBytes {
			return storageQuotaError(limit.StorageBytes, usage.StorageBytes, size)
		}

		sealed, err := d.cipher.seal(digest)
		if err != nil {
			return err
		}
		result = AppendResult{Version: head.Version + 1, End: size}
		// A full 64 KiB request plus its header can span two storage rows.
		// Publish both under one revision and one receipt.
		rows := 0
		if enabled || d.d2 || d2Key(head.Key) {
			_, isShare := source.(*shareWrite)
			addHot := int64(len(data))
			addEntries := d2ChunkCount(int64(len(data)))
			if !d2Key(head.Key) {
				ref := bodyRef{ID: id, Owner: owner, Key: head.Key, Hash: head.SHA256, Size: head.Size, Tail: head.AppendBytes, Version: head.Version, Type: head.Type, Encoding: head.Encoding}
				if verified == nil {
					*prepared = ref
					return errPrepareD2
				}
				if ref != *prepared {
					return &VersionConflict{Current: head.Version, At: head.VersionAt}
				}
				addHot += int64(len(verified))
				addEntries += d2ChunkCount(int64(len(verified)))
			}
			if err := d.checkWritePressure(ctx, tx, owner, addEntries, addHot, isShare); err != nil {
				return err
			}
			if !d2Key(head.Key) {
				if err := adoptD2(ctx, tx, owner, id, &head, verified); err != nil {
					return err
				}
			}
			if err := retireTx(ctx, tx, id, head, now); err != nil {
				return err
			}
			if err := insertD2(ctx, tx, owner, id, head.Key, head.Size, data); err != nil {
				return err
			}
		} else {
			for offset := 0; offset < len(data); offset += MaxAppendBytes {
				chunk := data[offset:min(offset+MaxAppendBytes, len(data))]
				if _, err = tx.Exec(ctx, "INSERT INTO content_appends(content_key,start_byte,revision,body,owner_id) VALUES($1,$2,$3,$4,$5)", head.Key, head.Size+int64(offset), result.Version, chunk, owner); err != nil {
					return err
				}
				rows++
			}
		}
		if _, err = tx.Exec(ctx, "INSERT INTO append_receipts(resource_id,request_id,digest,revision,end_byte,agent_id,instance_id,generation,start_byte) SELECT id,$2,$3,$4,$5,$6,$7,read_generation,$8 FROM resources WHERE id=$1", id, request, base64.RawURLEncoding.EncodeToString(sealed), result.Version, size, author, instance, head.Size); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `
 UPDATE resources SET content_size=$2,append_bytes=append_bytes+$3,version=$4,
 updated_at=$5,version_at=$5,content_sha256='',restored_from=NULL,version_message=$6 WHERE id=$1`, id, size, len(data), result.Version, now, message); err != nil {
			return err
		}
		if rows > 0 {
			// Lock the deployment before the account, as in release_append_usage.
			for _, q := range []struct {
				scope          string
				entries, bytes int64
			}{
				{"", 200000, 128 << 20}, {uuid.MustParse(owner).String(), 50000, 32 << 20},
			} {
				tag, err := tx.Exec(ctx, `INSERT INTO append_usage(scope,entries,bytes) VALUES ($1,$5,$2)
            ON CONFLICT(scope) DO UPDATE SET entries=append_usage.entries+$5,bytes=append_usage.bytes+$2
            WHERE append_usage.entries+$5<=$3 AND append_usage.bytes+$2<=$4`, q.scope, len(data), q.entries, q.bytes, rows)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return ErrAppendLimit
				}
			}
		}
		// Preserve the retry window even when compaction has released tail space.
		tag, err := tx.Exec(ctx, "UPDATE append_receipt_usage SET entries=entries+1 WHERE entries<200000")
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrAppendLimit
		}
		return nil
	})
	if err != nil {
		return AppendResult{}, err
	}
	return result, nil
}
