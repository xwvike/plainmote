package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Only pre-release D2 databases have flat pages. Rebuild one root at a time
// inside the schema transaction. Validate byte offsets before discarding the
// old directory. No content, version number or stream ID is rewritten.
func upgradeFlatD2(ctx context.Context, tx pgx.Tx) error {
	var flat bool
	if err := tx.QueryRow(ctx, "SELECT to_regclass('d2_branch') IS NOT NULL").Scan(&flat); err != nil {
		return err
	}
	if flat {
		if err := upgradeRoots(ctx, tx); err != nil {
			return err
		}
		var valid bool
		if err := tx.QueryRow(ctx, validateUpgradedD2).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return errD2Corrupt
		}
		if _, err := tx.Exec(ctx, "DROP TABLE d2_branch,d2_leaf,d2_pages"); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "ALTER TABLE d2_roots ALTER COLUMN node SET NOT NULL")
	return err
}

// Without the materialization fence PostgreSQL can push the STABLE function
// below UNION and walk the entire history again for every root and version.
const validateUpgradedD2 = `WITH targets AS MATERIALIZED (
  SELECT resource_id FROM d2_roots
  UNION SELECT id FROM resources WHERE content_key LIKE 'd2:%'
  UNION SELECT resource_id FROM resource_versions WHERE content_key LIKE 'd2:%'
) SELECT NOT EXISTS (SELECT FROM targets WHERE d2_intact(resource_id) IS NOT TRUE)`

// Use the published order to reuse the preceding tree. A missing predecessor
// only reduces sharing. The old directory, never version arithmetic, determines
// the bytes. A cursor avoids rescanning the already converted roots.
func upgradeRoots(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `DECLARE flat_roots NO SCROLL CURSOR FOR
 WITH revisions AS (
  SELECT id AS resource_id,content_key,version FROM resources WHERE content_key LIKE 'd2:%'
  UNION ALL SELECT resource_id,content_key,version FROM resource_versions WHERE content_key LIKE 'd2:%'
 )
 SELECT a.resource_id,a.root,a.base FROM d2_roots a
 LEFT JOIN revisions v ON v.resource_id=a.resource_id AND v.content_key=a.root
 WHERE a.node IS NULL GROUP BY a.root ORDER BY a.resource_id,min(v.version),a.root`); err != nil {
		return err
	}
	var prev flatTree
	for {
		var rid, key string
		var size int64
		err := tx.QueryRow(ctx, "FETCH NEXT FROM flat_roots").Scan(&rid, &key, &size)
		if err == pgx.ErrNoRows {
			break
		}
		if err != nil {
			return err
		}
		if rid != prev.resource {
			prev = flatTree{resource: rid}
		}
		tree := d2Tree{ctx, tx, rid}
		if err = prev.convert(tree, key, size); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "CLOSE flat_roots")
	return err
}

type flatSpan struct {
	stream string
	lo, n  int64
}

type flatTree struct {
	resource string
	root     *d2Node
	offsets  map[flatSpan]int64
}

// Group exact contiguous matches into a single slice of the previous tree.
// This also shares the middle of a document edited at *both* ends.
func (prev *flatTree) convert(tree d2Tree, key string, size int64) error {
	rows, err := tree.tx.Query(tree.ctx, `SELECT b.pos+l.off_,l.stream,l.lo,l.hi-l.lo
 FROM d2_branch b JOIN d2_leaf l USING(resource_id,page)
 WHERE b.resource_id=$1 AND b.root=$2 ORDER BY b.pos,l.off_`, tree.resourceID, key)
	if err != nil {
		return err
	}
	defer rows.Close()
	offsets := make(map[flatSpan]int64, len(prev.offsets))
	var root *d2Node
	var offset, start, end int64
	flush := func() error {
		if start == end {
			return nil
		}
		shared, err := tree.span(prev.root, start, end)
		if err != nil {
			return err
		}
		root, err = tree.join(root, shared)
		start = end
		return err
	}
	for rows.Next() {
		var pos int64
		var piece flatSpan
		if err = rows.Scan(&pos, &piece.stream, &piece.lo, &piece.n); err != nil {
			return err
		}
		if offset != pos || piece.n <= 0 || piece.n > size-offset {
			return errD2Corrupt
		}
		offsets[piece] = offset
		offset += piece.n
		old, match := prev.offsets[piece]
		if !match || old != end {
			if err = flush(); err != nil {
				return err
			}
		}
		if match {
			if start == end {
				start = old
			}
			end = old + piece.n
		} else {
			root, err = tree.join(root, leaf(piece.stream, piece.lo, piece.n))
			if err != nil {
				return err
			}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = flush(); err != nil {
		return err
	}
	if offset != size || root == nil || root.n != size {
		return errD2Corrupt
	}
	if err = tree.persist(root); err != nil {
		return err
	}
	if _, err = tree.tx.Exec(tree.ctx, "UPDATE d2_roots SET node=$1 WHERE root=$2", root.id, key); err != nil {
		return err
	}
	prev.root, prev.offsets = root, offsets
	return nil
}
