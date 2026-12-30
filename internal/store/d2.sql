-- A D2 key names one immutable base plus a growing byte stream. A version
-- specifies an exclusive high water mark in that stream (content_size).
-- Only the owning resource may share nodes and streams. Roots and segments
-- have independent lifetimes: an edit can keep bytes after the old root dies.
CREATE TABLE IF NOT EXISTS d2_roots (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  root text PRIMARY KEY CHECK (root LIKE 'd2:%'),
  base bigint NOT NULL CHECK (base > 0),
  UNIQUE(resource_id,root)
);
-- A database that has published D2 content never re-enters legacy mode.
CREATE TABLE IF NOT EXISTS d2_activation (
  active boolean PRIMARY KEY CHECK (active),
  enabled_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO d2_activation(active) SELECT true WHERE EXISTS (SELECT FROM d2_roots) ON CONFLICT DO NOTHING;

CREATE SEQUENCE IF NOT EXISTS d2_node_ids;
CREATE TABLE IF NOT EXISTS d2_nodes (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  node bigint NOT NULL CHECK (node>0),
  n bigint NOT NULL CHECK (n>0),
  height int NOT NULL CHECK(height BETWEEN 1 AND 64),
  stream text NOT NULL, lo bigint NOT NULL CHECK(lo>=0),
  l bigint NOT NULL, r bigint NOT NULL, split bigint NOT NULL,
  PRIMARY KEY(resource_id,node),
  CHECK ((height=1 AND stream LIKE 'd2:%' AND l=0 AND r=0 AND split=0)
      OR (height>1 AND stream='' AND lo=0 AND l>0 AND r>0 AND l<node AND r<node AND l<>r AND split>0 AND split<n))
);
-- Nullable only inside the schema upgrade transaction for existing flat roots.
ALTER TABLE d2_roots ADD COLUMN IF NOT EXISTS node bigint;

CREATE TABLE IF NOT EXISTS d2_packs (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  key text PRIMARY KEY, n bigint NOT NULL CHECK(n>0), digest text NOT NULL,
  UNIQUE(resource_id,key)
);
-- Legacy packs have no block hashes and continue to use full verification.
ALTER TABLE d2_packs ADD COLUMN IF NOT EXISTS block_hashes bytea;
CREATE TABLE IF NOT EXISTS d2_segments (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  stream text NOT NULL, lo bigint NOT NULL CHECK(lo>=0), hi bigint NOT NULL CHECK(hi>lo),
  body bytea, pack text, at_ bigint NOT NULL DEFAULT 0 CHECK(at_>=0),
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY(resource_id,stream,lo),
  FOREIGN KEY(resource_id,pack) REFERENCES d2_packs(resource_id,key) DEFERRABLE INITIALLY DEFERRED,
  CHECK ((pack IS NULL AND body IS NOT NULL AND octet_length(body)=hi-lo)
      OR (pack IS NOT NULL AND body IS NULL))
);
ALTER TABLE d2_segments ADD COLUMN IF NOT EXISTS digest bytea;
-- Establish a baseline for pre-upgrade hot segments once. Never re-bless
-- a subsequent missing digest at startup.
DO $$ BEGIN
 IF NOT EXISTS(SELECT FROM pg_constraint WHERE conrelid='d2_segments'::regclass AND conname='d2_hot_digest') THEN
  UPDATE d2_segments SET digest=sha256(body) WHERE body IS NOT NULL AND digest IS NULL;
  ALTER TABLE d2_segments ADD CONSTRAINT d2_hot_digest CHECK
   ((body IS NULL AND digest IS NULL) OR (body IS NOT NULL AND digest IS NOT NULL AND digest=sha256(body)));
 END IF;
END $$;
-- The package digest authenticates bytes, not their logical offsets. Bind
-- each final coalesced mapping separately. Backfill only on column creation.
CREATE OR REPLACE FUNCTION d2_mapping(rid uuid, stream_ text, lo_ bigint, hi_ bigint, pack_ text, off_ bigint)
RETURNS bytea LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT sha256(uuid_send(rid) || int8send(lo_) || int8send(hi_) || int8send(off_)
      || int4send(octet_length(stream_)) || textsend(stream_) || textsend(pack_))
$$;
DO $$ BEGIN
 IF NOT EXISTS(SELECT FROM pg_attribute WHERE attrelid='d2_segments'::regclass AND attname='mapping' AND NOT attisdropped) THEN
  ALTER TABLE d2_segments ADD COLUMN mapping bytea;
  UPDATE d2_segments SET mapping=d2_mapping(resource_id,stream,lo,hi,pack,at_) WHERE pack IS NOT NULL;
 END IF;
 IF NOT EXISTS(SELECT FROM pg_constraint WHERE conrelid='d2_segments'::regclass AND conname='d2_mapping_valid') THEN
  ALTER TABLE d2_segments ADD CONSTRAINT d2_mapping_valid CHECK
   (mapping IS NOT DISTINCT FROM d2_mapping(resource_id,stream,lo,hi,pack,at_));
 END IF;
END $$;

CREATE TABLE IF NOT EXISTS d2_pack_backoff(
 resource_id uuid PRIMARY KEY REFERENCES resources(id) ON DELETE CASCADE,
 until_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS d2_cold_candidates ON d2_segments(created_at,resource_id) WHERE pack IS NULL;
CREATE INDEX IF NOT EXISTS d2_pack_refs ON d2_segments(pack) WHERE pack IS NOT NULL;
CREATE TABLE IF NOT EXISTS d2_gc (
  resource_id uuid PRIMARY KEY REFERENCES resources(id) ON DELETE CASCADE,
  queued timestamptz NOT NULL DEFAULT now()
);
-- A second retirement must invalidate a sweep already in progress.
ALTER TABLE d2_gc ADD COLUMN IF NOT EXISTS ticket uuid NOT NULL DEFAULT gen_random_uuid();
CREATE INDEX IF NOT EXISTS d2_gc_order ON d2_gc(queued);

CREATE OR REPLACE FUNCTION d2_release_pack() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO blob_garbage(key,since,not_before) VALUES(OLD.key,now(),now()+interval '5 minutes')
  ON CONFLICT(key) DO UPDATE SET not_before=EXCLUDED.not_before;
  RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS release_pack ON d2_packs;
CREATE TRIGGER release_pack AFTER DELETE ON d2_packs FOR EACH ROW EXECUTE FUNCTION d2_release_pack();

DROP FUNCTION IF EXISTS d2_splice(uuid,text,text,bigint,bigint,bigint,bigint,bigint);
CREATE OR REPLACE FUNCTION d2_heads(rid uuid)
RETURNS TABLE(k text,sz bigint,tail bigint) LANGUAGE sql STABLE AS $$
 SELECT content_key,content_size,append_bytes FROM resources WHERE id=rid AND content_key LIKE 'd2:%'
 UNION ALL
 SELECT content_key,content_size,append_bytes FROM resource_versions WHERE resource_id=rid AND content_key LIKE 'd2:%'
$$;

-- UNION deduplicates shared subtrees across the whole history. Traversing
-- once per version would reintroduce quadratic work during collection.
CREATE OR REPLACE FUNCTION d2_live_nodes(rid uuid)
RETURNS TABLE(node bigint) LANGUAGE sql STABLE AS $$
 WITH RECURSIVE live(id) AS (
  SELECT r.node FROM d2_roots r WHERE r.resource_id=rid AND r.root IN (SELECT k FROM d2_heads(rid))
  UNION
  SELECT c FROM live x JOIN d2_nodes n ON n.resource_id=rid AND n.node=x.id
    CROSS JOIN LATERAL (VALUES (n.l),(n.r)) child(c) WHERE n.height>1
 ) SELECT id FROM live
$$;

-- After the mark sweep every remaining node is reachable. Reuse that
-- result for the segment and pack passes instead of walking the tree again.
DROP FUNCTION IF EXISTS d2_needed(uuid);
CREATE OR REPLACE FUNCTION d2_needed(rid uuid, filter_live boolean)
RETURNS TABLE(stream text,live int8multirange) LANGUAGE sql STABLE AS $$
 WITH refs AS (
  SELECT k s, int8range(sz-tail,max(sz)) span FROM d2_heads(rid) WHERE tail>0 GROUP BY k,sz-tail
  UNION ALL
  SELECT n.stream,int8range(n.lo,n.lo+n.n) FROM d2_nodes n WHERE n.resource_id=rid AND n.height=1
  AND (NOT filter_live OR n.node IN (SELECT node FROM d2_live_nodes(rid)))
 )
 SELECT s,range_agg(span) FROM refs GROUP BY s
$$;

-- Validate the graph independently from the reachability query. Decreasing
-- IDs exclude cycles. No missing child, hole or changed split may make live
-- bytes look unreachable. The sweep rechecks its generation before commit.
CREATE OR REPLACE FUNCTION d2_intact(rid uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS (
  SELECT FROM d2_heads(rid) h LEFT JOIN d2_roots a ON a.resource_id=rid AND a.root=h.k
  LEFT JOIN d2_nodes n ON n.resource_id=rid AND n.node=a.node
  WHERE n.n IS NULL OR n.n<>a.base OR a.base<>h.sz-h.tail OR h.tail<0
 ) AND NOT EXISTS (
  SELECT FROM d2_nodes p
  LEFT JOIN d2_nodes a ON a.resource_id=rid AND a.node=p.l
  LEFT JOIN d2_nodes b ON b.resource_id=rid AND b.node=p.r
  WHERE p.resource_id=rid AND p.height>1 AND
   (a.node IS NULL OR b.node IS NULL OR a.n<>p.split OR a.n+b.n<>p.n
    OR abs(a.height-b.height)>1 OR greatest(a.height,b.height)+1<>p.height)
 ) AND NOT EXISTS (
  SELECT FROM d2_needed(rid,false) n LEFT JOIN (
   SELECT stream,range_agg(int8range(lo,hi)) spans,sum(hi-lo) bytes FROM d2_segments
   WHERE resource_id=rid GROUP BY stream
  ) s USING(stream)
  WHERE s.spans IS NULL OR NOT s.spans @> n.live
   OR s.bytes<>(SELECT sum(upper(v)-lower(v)) FROM unnest(s.spans) v)
 ) AND NOT EXISTS (
  SELECT FROM d2_segments s LEFT JOIN d2_packs p ON p.resource_id=rid AND p.key=s.pack
   WHERE s.resource_id=rid AND ((s.pack IS NOT NULL AND (p.n IS NULL OR s.at_+s.hi-s.lo>p.n
      OR s.mapping IS DISTINCT FROM d2_mapping(s.resource_id,s.stream,s.lo,s.hi,s.pack,s.at_)))
    OR (s.body IS NOT NULL AND s.digest IS DISTINCT FROM sha256(s.body)))
 )
$$;

CREATE TABLE IF NOT EXISTS d2_readers (
  token uuid PRIMARY KEY, resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
  until_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS d2_readers_file ON d2_readers(resource_id,until_at);

-- Reject a head without its base, including an append from a writer
-- unaware of the D2 previous-version invariant.
CREATE OR REPLACE FUNCTION d2_validate_head() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.append_bytes<0 OR NOT EXISTS (SELECT FROM d2_roots WHERE root=NEW.content_key AND resource_id=NEW.id
     AND base=NEW.content_size-NEW.append_bytes) THEN RAISE EXCEPTION 'invalid D2 head'; END IF;
 IF TG_OP='UPDATE' AND NEW.version<>OLD.version AND NEW.content_key=OLD.content_key AND
    NOT EXISTS(SELECT FROM resource_versions WHERE resource_id=OLD.id AND version=OLD.version
    AND content_key=OLD.content_key AND content_size=OLD.content_size) THEN
    RAISE EXCEPTION 'append missing previous version';
 END IF;
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS validate_d2_head ON resources;
CREATE TRIGGER validate_d2_head AFTER INSERT OR UPDATE OF content_key,content_size,append_bytes,version ON resources
FOR EACH ROW WHEN (NEW.content_key LIKE 'd2:%') EXECUTE FUNCTION d2_validate_head();

CREATE OR REPLACE FUNCTION d2_validate_version() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.append_bytes<0 OR NOT EXISTS(SELECT FROM d2_roots WHERE resource_id=NEW.resource_id AND root=NEW.content_key
   AND base=NEW.content_size-NEW.append_bytes) THEN
   RAISE EXCEPTION 'invalid D2 version';
 END IF;
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS validate_d2_version ON resource_versions;
CREATE TRIGGER validate_d2_version AFTER INSERT OR UPDATE OF resource_id,content_key,content_size,append_bytes ON resource_versions
FOR EACH ROW WHEN (NEW.content_key LIKE 'd2:%') EXECUTE FUNCTION d2_validate_version();

-- A stale compatible worker must never commit an unversioned append after
-- another instance has activated D2. Existing tails remain readable.
CREATE OR REPLACE FUNCTION d2_guard_legacy_append() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF EXISTS(SELECT FROM d2_activation) THEN
  RAISE EXCEPTION 'D2 active: legacy append prohibited';
 END IF;
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS guard_legacy_append ON content_appends;
CREATE TRIGGER guard_legacy_append BEFORE INSERT ON content_appends
FOR EACH ROW EXECUTE FUNCTION d2_guard_legacy_append();

-- Track unarchived hot D2 segments (pack IS NULL) in O(1) per account and
-- deployment-wide, matching append_usage's canonical lock order ('' first).
ALTER TABLE d2_segments ADD COLUMN IF NOT EXISTS owner_id UUID;
CREATE TABLE IF NOT EXISTS d2_hot_usage (
  scope TEXT PRIMARY KEY,
  entries BIGINT NOT NULL DEFAULT 0 CHECK (entries >= 0),
  bytes BIGINT NOT NULL DEFAULT 0 CHECK (bytes >= 0)
);
DROP TRIGGER IF EXISTS d2_hot_usage_ins ON d2_segments;
DROP TRIGGER IF EXISTS d2_hot_usage_del ON d2_segments;
DROP TRIGGER IF EXISTS d2_hot_usage_upd ON d2_segments;
DROP TRIGGER IF EXISTS d2_fill_owner_ins ON d2_segments;
DROP TRIGGER IF EXISTS d2_fill_owner_res ON resources;

-- Backfill any ownerless segments (e.g. from older binaries) and reconcile
-- d2_hot_usage under the SHARE ROW EXCLUSIVE lock held by trigger DDL above.
UPDATE d2_segments s SET owner_id = r.owner_id FROM resources r
WHERE s.resource_id = r.id AND s.owner_id IS NULL;

DO $$ BEGIN
  IF EXISTS (
    WITH actual AS (
      SELECT ''::text AS scope, count(*)::bigint AS entries, coalesce(sum(hi-lo),0)::bigint AS bytes
      FROM d2_segments WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, count(*)::bigint, coalesce(sum(hi-lo),0)::bigint
      FROM d2_segments WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
    )
    SELECT 1 FROM actual a FULL OUTER JOIN d2_hot_usage u USING(scope)
    WHERE coalesce(a.entries,0) <> coalesce(u.entries,0)
       OR coalesce(a.bytes,0) <> coalesce(u.bytes,0)
       OR (a.scope = '' AND u.scope IS NULL)
  ) THEN
    WITH actual AS (
      SELECT ''::text AS scope, count(*)::bigint AS entries, coalesce(sum(hi-lo),0)::bigint AS bytes
      FROM d2_segments WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, count(*)::bigint, coalesce(sum(hi-lo),0)::bigint
      FROM d2_segments WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
    ), cleared AS (
      DELETE FROM d2_hot_usage u WHERE u.scope <> '' AND NOT EXISTS (SELECT 1 FROM actual a WHERE a.scope = u.scope)
    )
    INSERT INTO d2_hot_usage(scope, entries, bytes)
    SELECT scope, entries, bytes FROM actual ORDER BY scope
    ON CONFLICT(scope) DO UPDATE SET entries = EXCLUDED.entries, bytes = EXCLUDED.bytes;
  END IF;
END $$;

-- Keep legacy writers (that omit owner_id on d2_segments) consistent in real
-- time: resolve owner_id immediately when resources exists, or when the new
-- resource row is inserted right after deferred d2_segments insertion.
CREATE OR REPLACE FUNCTION d2_fill_owner_segment() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.owner_id IS NULL THEN
    SELECT owner_id INTO NEW.owner_id FROM resources WHERE id = NEW.resource_id;
  END IF;
  RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION d2_fill_owner_resource() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  UPDATE d2_segments SET owner_id = NEW.owner_id
  WHERE resource_id = NEW.id AND owner_id IS NULL;
  RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION d2_track_hot_insert() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM added WHERE pack IS NULL) THEN
    WITH delta AS (
      SELECT ''::text AS scope, count(*)::bigint AS n, coalesce(sum(hi-lo),0)::bigint AS b
      FROM added WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, count(*)::bigint, coalesce(sum(hi-lo),0)::bigint
      FROM added WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
    )
    INSERT INTO d2_hot_usage(scope, entries, bytes)
    SELECT scope, n, b FROM delta ORDER BY scope
    ON CONFLICT(scope) DO UPDATE SET entries=d2_hot_usage.entries+EXCLUDED.entries, bytes=d2_hot_usage.bytes+EXCLUDED.bytes;
  END IF;
  RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION d2_track_hot_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM removed WHERE pack IS NULL) THEN
    WITH delta AS (
      SELECT ''::text AS scope, count(*)::bigint AS n, coalesce(sum(hi-lo),0)::bigint AS b
      FROM removed WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, count(*)::bigint, coalesce(sum(hi-lo),0)::bigint
      FROM removed WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
    ), locked AS (
      SELECT u.scope, d.n, d.b FROM d2_hot_usage u JOIN delta d USING(scope) ORDER BY u.scope FOR UPDATE
    )
    UPDATE d2_hot_usage u SET entries=u.entries-l.n, bytes=u.bytes-l.b FROM locked l WHERE u.scope=l.scope;
  END IF;
  RETURN NULL;
END $$;

CREATE OR REPLACE FUNCTION d2_track_hot_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM removed WHERE pack IS NULL) OR EXISTS (SELECT 1 FROM added WHERE pack IS NULL) THEN
    WITH raw AS (
      SELECT ''::text AS scope, count(*)::bigint AS n, coalesce(sum(hi-lo),0)::bigint AS b
      FROM added WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, count(*)::bigint, coalesce(sum(hi-lo),0)::bigint
      FROM added WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
      UNION ALL
      SELECT ''::text, -count(*)::bigint, -coalesce(sum(hi-lo),0)::bigint
      FROM removed WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, -count(*)::bigint, -coalesce(sum(hi-lo),0)::bigint
      FROM removed WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
    ), delta AS (
      SELECT scope, sum(n)::bigint AS n, sum(b)::bigint AS b FROM raw GROUP BY scope HAVING sum(n)<>0 OR sum(b)<>0
    )
    INSERT INTO d2_hot_usage(scope, entries, bytes)
    SELECT scope, greatest(n, 0), greatest(b, 0) FROM delta WHERE n>0 OR b>0 ORDER BY scope
    ON CONFLICT(scope) DO UPDATE SET entries=d2_hot_usage.entries+EXCLUDED.entries, bytes=d2_hot_usage.bytes+EXCLUDED.bytes;

    WITH raw AS (
      SELECT ''::text AS scope, count(*)::bigint AS n, coalesce(sum(hi-lo),0)::bigint AS b
      FROM added WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, count(*)::bigint, coalesce(sum(hi-lo),0)::bigint
      FROM added WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
      UNION ALL
      SELECT ''::text, -count(*)::bigint, -coalesce(sum(hi-lo),0)::bigint
      FROM removed WHERE pack IS NULL
      UNION ALL
      SELECT owner_id::text, -count(*)::bigint, -coalesce(sum(hi-lo),0)::bigint
      FROM removed WHERE pack IS NULL AND owner_id IS NOT NULL GROUP BY owner_id
    ), delta AS (
      SELECT scope, greatest(-sum(n),0)::bigint AS n, greatest(-sum(b),0)::bigint AS b FROM raw GROUP BY scope HAVING sum(n)<0 OR sum(b)<0
    ), locked AS (
      SELECT u.scope, d.n, d.b FROM d2_hot_usage u JOIN delta d USING(scope) ORDER BY u.scope FOR UPDATE
    )
    UPDATE d2_hot_usage u SET entries=u.entries-l.n, bytes=u.bytes-l.b FROM locked l WHERE u.scope=l.scope;
  END IF;
  RETURN NULL;
END $$;

CREATE TRIGGER d2_fill_owner_ins BEFORE INSERT ON d2_segments
FOR EACH ROW WHEN (NEW.owner_id IS NULL) EXECUTE FUNCTION d2_fill_owner_segment();
CREATE TRIGGER d2_fill_owner_res AFTER INSERT ON resources
FOR EACH ROW WHEN (NEW.content_key LIKE 'd2:%') EXECUTE FUNCTION d2_fill_owner_resource();
CREATE TRIGGER d2_hot_usage_ins AFTER INSERT ON d2_segments
REFERENCING NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION d2_track_hot_insert();
CREATE TRIGGER d2_hot_usage_del AFTER DELETE ON d2_segments
REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION d2_track_hot_delete();
CREATE TRIGGER d2_hot_usage_upd AFTER UPDATE ON d2_segments
REFERENCING OLD TABLE AS removed NEW TABLE AS added FOR EACH STATEMENT EXECUTE FUNCTION d2_track_hot_update();
