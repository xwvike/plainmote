-- A D2 key names one immutable base plus a growing byte stream. A version
-- specifies an exclusive high water mark in that stream (content_size).
-- Only the owning resource may share pages and streams. Roots and segments
-- have independent lifetimes: an edit can keep bytes after the old root dies.
CREATE TABLE IF NOT EXISTS d2_roots (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  root text PRIMARY KEY CHECK (root LIKE 'd2:%'),
  base bigint NOT NULL CHECK (base > 0),
  UNIQUE(resource_id,root)
);
CREATE TABLE IF NOT EXISTS d2_pages (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  page bigint GENERATED ALWAYS AS IDENTITY,
  PRIMARY KEY(resource_id,page)
);
CREATE TABLE IF NOT EXISTS d2_branch (
  resource_id uuid NOT NULL, root text NOT NULL, pos bigint NOT NULL CHECK(pos>=0),
  page bigint NOT NULL, n bigint NOT NULL CHECK(n>0),
  PRIMARY KEY(root,pos),
  FOREIGN KEY(resource_id,root) REFERENCES d2_roots(resource_id,root) ON DELETE CASCADE,
  FOREIGN KEY(resource_id,page) REFERENCES d2_pages(resource_id,page)
);
CREATE INDEX IF NOT EXISTS d2_page_refs ON d2_branch(resource_id,page);
CREATE TABLE IF NOT EXISTS d2_leaf (
  resource_id uuid NOT NULL, page bigint NOT NULL, off_ bigint NOT NULL CHECK(off_>=0),
  stream text NOT NULL, lo bigint NOT NULL CHECK(lo>=0), hi bigint NOT NULL CHECK(hi>lo),
  PRIMARY KEY(resource_id,page,off_),
  FOREIGN KEY(resource_id,page) REFERENCES d2_pages(resource_id,page) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS d2_packs (
  resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
  key text PRIMARY KEY, n bigint NOT NULL CHECK(n>0), digest text NOT NULL,
  UNIQUE(resource_id,key)
);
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
CREATE INDEX IF NOT EXISTS d2_cold_candidates ON d2_segments(created_at,resource_id) WHERE pack IS NULL;
CREATE INDEX IF NOT EXISTS d2_pack_refs ON d2_segments(pack) WHERE pack IS NOT NULL;
CREATE TABLE IF NOT EXISTS d2_gc (
  resource_id uuid PRIMARY KEY REFERENCES resources(id) ON DELETE CASCADE,
  queued timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS d2_gc_order ON d2_gc(queued);

CREATE OR REPLACE FUNCTION d2_release_pack() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  INSERT INTO blob_garbage(key,since,not_before) VALUES(OLD.key,now(),now()+interval '5 minutes')
  ON CONFLICT(key) DO UPDATE SET not_before=EXCLUDED.not_before;
  RETURN NULL;
END $$;
DROP TRIGGER IF EXISTS release_pack ON d2_packs;
CREATE TRIGGER release_pack AFTER DELETE ON d2_packs FOR EACH ROW EXECUTE FUNCTION d2_release_pack();

-- Install a splice from an already locked source. Positions are relative
-- inside leaves, so a length change only shifts untouched directory entries.
CREATE OR REPLACE FUNCTION d2_splice(rid uuid, dest text, src text, size0 bigint,
 tail bigint, start_ bigint, rm bigint, ins bigint) RETURNS void LANGUAGE plpgsql AS $$
DECLARE
  a bigint:=size0-tail; last_ bigint; p bigint:=0; local_ bigint:=0;
  count_ int:=0; target bigint; rec record;
BEGIN
 IF start_<0 OR rm<0 OR start_+rm>size0 OR ins<0 OR tail<0 OR a<0 THEN
   RAISE EXCEPTION 'invalid D2 splice';
 END IF;
 IF src<>'' AND NOT EXISTS (SELECT FROM d2_roots WHERE resource_id=rid AND root=src AND base=a) THEN
   RAISE EXCEPTION 'invalid D2 source';
 END IF;
 INSERT INTO d2_roots VALUES(rid,dest,size0-rm+ins);
 SELECT max(pos) INTO last_ FROM d2_branch WHERE root=src;
 INSERT INTO d2_branch
 SELECT rid,dest,CASE WHEN pos>=start_+rm THEN pos+ins-rm ELSE pos END,page,n
 FROM d2_branch WHERE root=src AND pos<>last_ AND (pos+n<=start_ OR pos>=start_+rm);
 FOR rec IN
 WITH part AS (
   SELECT b.pos+l.off_ x,l.stream,l.lo,l.hi FROM d2_branch b JOIN d2_leaf l USING(resource_id,page)
   WHERE b.root=src AND (b.pos=last_ OR (b.pos+b.n>start_ AND b.pos<start_+rm))
   UNION ALL SELECT a,src,a,size0 WHERE tail>0
 ), spans AS (
   SELECT x,stream,lo,least(hi,lo+start_-x) hi FROM part WHERE x<start_
   UNION ALL SELECT start_,dest,0,ins WHERE ins>0
   UNION ALL SELECT greatest(x,start_+rm)+ins-rm,stream,lo+greatest(0,start_+rm-x),hi
   FROM part WHERE x+hi-lo>start_+rm
 ) SELECT * FROM spans ORDER BY x
 LOOP
   IF count_=0 OR count_>=32 OR p+local_<>rec.x THEN
     IF count_>0 THEN INSERT INTO d2_branch VALUES(rid,dest,p,target,local_); END IF;
     INSERT INTO d2_pages(resource_id) VALUES(rid) RETURNING page INTO target;
     p:=rec.x; local_:=0; count_:=0;
   END IF;
   INSERT INTO d2_leaf VALUES(rid,target,local_,rec.stream,rec.lo,rec.hi);
   local_:=local_+rec.hi-rec.lo; count_:=count_+1;
 END LOOP;
 IF count_>0 THEN INSERT INTO d2_branch VALUES(rid,dest,p,target,local_); END IF;
 IF (SELECT coalesce(sum(n),0) FROM d2_branch WHERE root=dest)<>size0-rm+ins THEN
   RAISE EXCEPTION 'incomplete D2 manifest';
 END IF;
END $$;

-- Recompute reachability from published versions only. An old tail may
-- remain live through a later edit even when no version names its root.
CREATE OR REPLACE FUNCTION d2_needed(rid uuid)
RETURNS TABLE(stream text,live int8multirange) LANGUAGE sql STABLE AS $$
 WITH heads AS (
  SELECT content_key,content_size,append_bytes FROM resources WHERE id=rid AND content_key LIKE 'd2:%'
  UNION ALL
  SELECT content_key,content_size,append_bytes FROM resource_versions WHERE resource_id=rid AND content_key LIKE 'd2:%'
 ), refs AS (
  SELECT content_key s, int8range(content_size-append_bytes,max(content_size)) span FROM heads WHERE append_bytes>0 GROUP BY content_key,content_size-append_bytes
  UNION ALL
  SELECT l.stream,int8range(l.lo,l.hi) FROM d2_leaf l WHERE l.resource_id=rid AND EXISTS (
    SELECT FROM d2_branch b JOIN heads h ON h.content_key=b.root
    WHERE b.resource_id=rid AND b.page=l.page)
 )
 SELECT s,range_agg(span) FROM refs GROUP BY s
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
