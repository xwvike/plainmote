package store

import (
	"context"
	"errors"
	"time"
)

type ObjectTotals struct {
	Objects int64 `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

func (t *ObjectTotals) add(size int64) { t.Objects++; t.Bytes += size }

type Reconciliation struct {
	Started        time.Time    `json:"started_at"`
	Finished       time.Time    `json:"finished_at"`
	Bucket         ObjectTotals `json:"bucket"`
	Unreferenced   ObjectTotals `json:"unreferenced"`
	Missing        ObjectTotals `json:"missing_published"`
	SizeMismatches int64        `json:"size_mismatches"`
}

// Reconcile streams one SQL snapshot and one listing. Only published bodies
// must exist. A staging reservation or pending deletion may have no object.
func (d *Store) Reconcile(ctx context.Context) (Reconciliation, error) {
	result := Reconciliation{Started: time.Now().UTC()}
	lister, ok := d.blobs.(interface {
		WalkObjects(context.Context, func(string, int64) error) error
	})
	if !ok {
		return result, errors.New("object listing unsupported")
	}
	rows, err := d.db.Query(ctx, `
SELECT DISTINCT ON (key COLLATE "C") key, size FROM (
 SELECT content_key AS key, content_size - append_bytes AS size FROM resources
 UNION ALL SELECT content_key, content_size - append_bytes FROM resource_versions
 UNION ALL SELECT key,n FROM d2_packs
 UNION ALL SELECT staging_key, -1 FROM staged_uploads
 UNION ALL SELECT key, -1 FROM blob_garbage
) refs WHERE key <> '' AND key NOT LIKE 'pg:%' AND key NOT LIKE 'd2:%' ORDER BY key COLLATE "C", size DESC`)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	var key string
	var size int64
	advance := func() error {
		if !rows.Next() {
			key = ""
			return rows.Err()
		}
		return rows.Scan(&key, &size)
	}
	if err := advance(); err != nil {
		return result, err
	}
	missing := func() error {
		if size >= 0 {
			result.Missing.add(size)
		}
		return advance()
	}
	var previous string
	err = lister.WalkObjects(ctx, func(actual string, bytes int64) error {
		if actual <= previous {
			return errors.New("object listing out of order")
		}
		previous = actual
		result.Bucket.add(bytes)
		for key != "" && key < actual {
			if err := missing(); err != nil {
				return err
			}
		}
		if key != actual {
			result.Unreferenced.add(bytes)
			return nil
		}
		if size >= 0 && size != bytes {
			result.SizeMismatches++
		}
		return advance()
	})
	if err != nil {
		return result, err
	}
	for key != "" {
		if err := missing(); err != nil {
			return result, err
		}
	}
	result.Finished = time.Now().UTC()
	return result, nil
}
