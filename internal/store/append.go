package store

import (
	"context"
	"encoding/base64"
	"errors"
	"strconv"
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

// AppendResource serializes receipt lookup, byte allocation, publication and
// quota accounting under the existing user -> resource lock order. Each
// caller supplies a stable request UUID. Retries return the original revision.
func (d *Store) AppendResource(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64) (AppendResult, error) {
	return d.appendResource(ctx, owner, id, requestID, data, maxContent, nil, nil)
}

func (d *Store) AppendAsAgent(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64, agent Agent) (AppendResult, error) {
	return d.appendResource(ctx, owner, id, requestID, data, maxContent, &agent, nil)
}

func (d *Store) appendResource(ctx context.Context, owner, id, requestID string, data []byte, maxContent int64, agent *Agent, task *TaskCommand) (AppendResult, error) {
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
	var author, instance any
	if agent != nil {
		author, instance = agent.access.GrantID, agent.Instance
		digest += ":" + agent.access.GrantID + ":" + agent.Instance
	}
	if task != nil {
		digest += ":task:" + task.ID + ":" + strconv.FormatInt(task.Revision, 10)
	}
	var result AppendResult
	var dropped []string
	err = d.withTx(ctx, func(tx pgx.Tx) error {
		limit, usage, err := quotaGate(ctx, tx, owner, id, time.Now().UTC())
		if err != nil {
			return err
		}
		head, err := lockContentTx(ctx, tx, owner, id)
		if err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRow(ctx, "SELECT suspended_at IS NULL FROM users WHERE id=$1", owner).Scan(&active); err != nil {
			return err
		}
		if !active || head.TakenDown {
			return ErrNotFound
		}
		if head.QuickShare || head.Sealed || head.Key == "" || head.Encoding != defaultTextEncoding || !TextLike(head.Type) {
			return ErrNotAppendable
		}
		if agent != nil {
			if agent.access.FolderID != "" {
				if err := checkProjectTx(agent.access.ProjectContext(ctx), tx, owner, id, OAuthScopeAppend); err != nil {
					return err
				}
			} else if err := agent.check(ctx, tx, owner, OAuthScopeAppend); err != nil {
				return err
			}
		}
		if task != nil {
			if err := agent.check(ctx, tx, owner, OAuthScopeRead); err != nil {
				return err
			}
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
		if task != nil {
			if err := finishTaskTx(ctx, tx, id, head.Version, *agent, *task); err != nil {
				return err
			}
		} else if agent != nil {
			// A stale worker must not bypass the lease via the ordinary append tool.
			var assigned bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM agent_tasks WHERE resource_id=$1 AND base_version=$2 AND NOT done)", id, head.Version).Scan(&assigned); err != nil {
				return err
			}
			if assigned {
				return ErrTaskConflict
			}
		}
		size := head.Size + int64(len(data))
		if size > maxContent || size > maxAppendDocument {
			return ErrAppendLimit
		}
		if size > limit.StorageBytes-usage.StorageBytes {
			return storageQuotaError(limit.StorageBytes, usage.StorageBytes, size)
		}

		// An append-only grant must never evict another resource's history.
		if agent != nil && (agent.access.FolderID != "" || !agent.access.Has(OAuthScopeWrite)) && usage.HistoryBytes > limit.StorageBytes-usage.StorageBytes-size {
			return ErrAppendLimit
		}
		sealed, err := d.cipher.seal(digest)
		if err != nil {
			return err
		}
		result = AppendResult{Version: head.Version + 1, End: size}
		if _, err = tx.Exec(ctx, "INSERT INTO content_appends(content_key,start_byte,revision,body,owner_id) VALUES($1,$2,$3,$4,$5)", head.Key, head.Size, result.Version, data, owner); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "INSERT INTO append_receipts(resource_id,request_id,digest,revision,end_byte,agent_id,instance_id,generation,start_byte) SELECT id,$2,$3,$4,$5,$6,$7,read_generation,$8 FROM resources WHERE id=$1", id, request, base64.RawURLEncoding.EncodeToString(sealed), result.Version, size, author, instance, head.Size); err != nil {
			return err
		}
		now := time.Now().UTC()
		if !now.After(head.VersionAt) {
			now = head.VersionAt.Add(time.Microsecond)
		}
		if _, err = tx.Exec(ctx, `
 UPDATE resources SET content_size=$2,append_bytes=append_bytes+$3,version=$4,
 updated_at=$5,version_at=$5,content_sha256='',restored_from=NULL WHERE id=$1`, id, size, len(data), result.Version, now); err != nil {
			return err
		}
		if usage.HistoryBytes > limit.StorageBytes-usage.StorageBytes-size {
			dropped, err = trimHistoryTx(ctx, tx, owner, "", limit.StorageBytes)
		}
		if err != nil {
			return err
		}
		// Lock the deployment before the account, as in release_append_usage.
		for _, q := range []struct {
			scope          string
			entries, bytes int64
		}{
			{"", 200000, 128 << 20}, {uuid.MustParse(owner).String(), 50000, 32 << 20},
		} {
			tag, err := tx.Exec(ctx, `INSERT INTO append_usage(scope,entries,bytes) VALUES ($1,1,$2)
            ON CONFLICT(scope) DO UPDATE SET entries=append_usage.entries+1,bytes=append_usage.bytes+$2
            WHERE append_usage.entries<$3 AND append_usage.bytes+$2<=$4`, q.scope, len(data), q.entries, q.bytes)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrAppendLimit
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
	d.dropObjects(ctx, dropped)
	return result, nil
}
