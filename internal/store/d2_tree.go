package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// A persistent AVL rope. Only leaves address bytes. A branch stores lengths
// relative to its children, so prepending never shifts the rest of the tree.
// Committed nodes are immutable. A splice loads only the paths it touches and
// persists only nodes reachable from its final root, never intermediate joins.
type d2Node struct {
	id, n, lo   int64
	height      int
	stream      string
	left, right *d2Node
}

func leaf(stream string, lo, n int64) *d2Node {
	if n == 0 {
		return nil
	}
	return &d2Node{n: n, height: 1, stream: stream, lo: lo}
}

func branch(l, r *d2Node) *d2Node {
	return &d2Node{left: l, right: r, n: l.n + r.n, height: 1 + max(l.height, r.height)}
}

type d2Tree struct {
	ctx        context.Context
	tx         pgx.Tx
	resourceID string
}

func (t d2Tree) expand(x *d2Node) error {
	if x.height == 1 || x.left != nil {
		return nil
	}
	l, r := new(d2Node), new(d2Node)
	var split int64
	err := t.tx.QueryRow(t.ctx, `SELECT p.split,
 l.node,l.n,l.height,l.stream,l.lo,r.node,r.n,r.height,r.stream,r.lo
 FROM d2_nodes p JOIN d2_nodes l ON l.resource_id=p.resource_id AND l.node=p.l
 JOIN d2_nodes r ON r.resource_id=p.resource_id AND r.node=p.r
 WHERE p.resource_id=$1 AND p.node=$2`, t.resourceID, x.id).Scan(&split, &l.id, &l.n, &l.height, &l.stream, &l.lo, &r.id, &r.n, &r.height, &r.stream, &r.lo)
	if errors.Is(err, pgx.ErrNoRows) {
		return errD2Corrupt
	}
	if err != nil {
		return err
	}
	if split != l.n || x.n != l.n+r.n || x.height != 1+max(l.height, r.height) || max(l.height, r.height)-min(l.height, r.height) > 1 {
		return errD2Corrupt
	}
	x.left, x.right = l, r
	return nil
}

// Join descends the taller spine. At most a double rotation is needed at
// each return. Nodes on the opposite spine can be reused by every version.
func (t d2Tree) join(a, b *d2Node) (*d2Node, error) {
	if a == nil {
		return b, nil
	}
	if b == nil {
		return a, nil
	}
	if a.height > b.height+1 {
		if err := t.expand(a); err != nil {
			return nil, err
		}
		m, err := t.join(a.right, b)
		if err != nil {
			return nil, err
		}
		if m.height <= a.left.height+1 {
			return branch(a.left, m), nil
		}
		if err = t.expand(m); err != nil {
			return nil, err
		}
		if m.right.height >= m.left.height {
			return branch(branch(a.left, m.left), m.right), nil
		}
		if err = t.expand(m.left); err != nil {
			return nil, err
		}
		return branch(branch(a.left, m.left.left), branch(m.left.right, m.right)), nil
	}
	if b.height > a.height+1 {
		if err := t.expand(b); err != nil {
			return nil, err
		}
		m, err := t.join(a, b.left)
		if err != nil {
			return nil, err
		}
		if m.height <= b.right.height+1 {
			return branch(m, b.right), nil
		}
		if err = t.expand(m); err != nil {
			return nil, err
		}
		if m.left.height >= m.right.height {
			return branch(m.left, branch(m.right, b.right)), nil
		}
		if err = t.expand(m.right); err != nil {
			return nil, err
		}
		return branch(branch(m.left, m.right.left), branch(m.right.right, b.right)), nil
	}
	return branch(a, b), nil
}

func (t d2Tree) span(x *d2Node, lo, hi int64) (*d2Node, error) {
	if lo == hi {
		return nil, nil
	}
	if x == nil || lo < 0 || hi > x.n || hi < lo {
		return nil, errD2Corrupt
	}
	if lo == 0 && hi == x.n {
		return x, nil
	}
	if x.height == 1 {
		return leaf(x.stream, x.lo+lo, hi-lo), nil
	}
	if err := t.expand(x); err != nil {
		return nil, err
	}
	k := x.left.n
	if hi <= k {
		return t.span(x.left, lo, hi)
	}
	if lo >= k {
		return t.span(x.right, lo-k, hi-k)
	}
	l, err := t.span(x.left, lo, k)
	if err != nil {
		return nil, err
	}
	r, err := t.span(x.right, 0, hi-k)
	if err != nil {
		return nil, err
	}
	return t.join(l, r)
}

func (t d2Tree) splice(s splice, key string) (*d2Node, error) {
	var src *d2Node
	if s.source != "" {
		src = new(d2Node)
		err := t.tx.QueryRow(t.ctx, `SELECT n.node,n.n,n.height,n.stream,n.lo FROM d2_roots r
    JOIN d2_nodes n USING(resource_id,node) WHERE r.resource_id=$1 AND root=$2 AND r.base=$3 AND n.n=r.base`, t.resourceID, s.source, s.size-s.tail).Scan(&src.id, &src.n, &src.height, &src.stream, &src.lo)
		if err != nil {
			return nil, err
		}
		src, err = t.join(src, leaf(s.source, s.size-s.tail, s.tail))
		if err != nil {
			return nil, err
		}
	}
	l, err := t.span(src, 0, s.at)
	if err != nil {
		return nil, err
	}
	r, err := t.span(src, s.at+s.remove, s.size)
	if err != nil {
		return nil, err
	}
	var offset int64
	for _, span := range s.shared {
		l, err = t.join(l, leaf(key, offset, span.literal-offset))
		if err != nil {
			return nil, err
		}
		part, err := t.span(src, span.start, span.start+span.n)
		if err != nil {
			return nil, err
		}
		l, err = t.join(l, part)
		if err != nil {
			return nil, err
		}
		offset = span.literal
	}
	l, err = t.join(l, leaf(key, offset, int64(len(s.insert))-offset))
	if err != nil {
		return nil, err
	}
	return t.join(l, r)
}

// Allocate IDs in postorder in one round trip, then publish the batch.
// Both children precede their parent, including when they are shared.
func (t d2Tree) persist(root *d2Node) error {
	var nodes []*d2Node
	var visit func(*d2Node)
	visit = func(x *d2Node) {
		if x == nil || x.id != 0 {
			return
		}
		visit(x.left)
		visit(x.right)
		nodes = append(nodes, x)
	}
	visit(root)
	if len(nodes) == 0 {
		return nil
	}
	var ids []int64
	if err := t.tx.QueryRow(t.ctx, `SELECT array_agg(id ORDER BY i) FROM (
 SELECT i,nextval('d2_node_ids') id FROM generate_series(1,$1::int) i ORDER BY i) q`, len(nodes)).Scan(&ids); err != nil {
		return err
	}
	sizes, lo := make([]int64, len(nodes)), make([]int64, len(nodes))
	left, right := make([]int64, len(nodes)), make([]int64, len(nodes))
	split := make([]int64, len(nodes))
	heights := make([]int32, len(nodes))
	streams := make([]string, len(nodes))
	for i, x := range nodes {
		x.id = ids[i]
		sizes[i], heights[i], streams[i], lo[i] = x.n, int32(x.height), x.stream, x.lo
		if x.left != nil {
			left[i], right[i], split[i] = x.left.id, x.right.id, x.left.n
		}
	}
	_, err := t.tx.Exec(t.ctx, `INSERT INTO d2_nodes(resource_id,node,n,height,stream,lo,l,r,split)
 SELECT $1,* FROM unnest($2::bigint[],$3::bigint[],$4::int[],$5::text[],$6::bigint[],$7::bigint[],$8::bigint[],$9::bigint[])`, t.resourceID, ids, sizes, heights, streams, lo, left, right, split)
	return err
}
