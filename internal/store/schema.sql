CREATE TABLE IF NOT EXISTS users (
  id UUID PRIMARY KEY,
  github_id TEXT NOT NULL UNIQUE,
  login TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  avatar_url TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL,
  -- Quick shares made by this account are encrypted in the browser. Off
  -- unless the account turns it on in its settings.
  e2ee BOOLEAN NOT NULL DEFAULT FALSE
);
ALTER TABLE users ADD COLUMN IF NOT EXISTS e2ee BOOLEAN NOT NULL DEFAULT FALSE;
-- An account the operator has suspended: it cannot sign in and its links
-- deliver nothing, but nothing it holds is deleted. The reason is shown to
-- its owner at sign-in.
ALTER TABLE users ADD COLUMN IF NOT EXISTS suspended_at TIMESTAMPTZ;
ALTER TABLE users ADD COLUMN IF NOT EXISTS suspended_reason TEXT NOT NULL DEFAULT '';
-- When the account last signed in, for the operator's overview.
ALTER TABLE users ADD COLUMN IF NOT EXISTS last_signed_in_at TIMESTAMPTZ;

CREATE TABLE IF NOT EXISTS plans (
  id UUID PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  max_resources INTEGER NOT NULL CHECK (max_resources >= 0),
  max_storage BIGINT NOT NULL CHECK (max_storage >= 0),
  is_default BOOLEAN NOT NULL DEFAULT FALSE,
  valid_from TIMESTAMPTZ,
  valid_until TIMESTAMPTZ,
  created_at TIMESTAMPTZ,
  updated_at TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS plans_default_idx ON plans ((1)) WHERE is_default;

-- An account is limited by storage. The resource count is a fuse against a
-- flood of tiny files, set far above what the storage allows in practice.
INSERT INTO plans (id, name, max_resources, max_storage, is_default, created_at)
VALUES (gen_random_uuid(), 'default', 1000, 104857600, TRUE, now())
ON CONFLICT (name) DO NOTHING;
-- The default plan used to be 20 resources and 10 MiB. Raised only where it
-- still reads exactly that, so a plan an operator has changed is left alone.
UPDATE plans SET max_resources = 1000, max_storage = 104857600, updated_at = now()
WHERE name = 'default' AND max_resources = 20 AND max_storage = 10485760;

CREATE TABLE IF NOT EXISTS user_plans (
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  plan_id UUID NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
  granted_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ,
  PRIMARY KEY (user_id, plan_id)
);
CREATE INDEX IF NOT EXISTS user_plans_plan_idx ON user_plans(plan_id);

-- The account every anonymous paste belongs to. A real row rather than a null
-- owner, so owner_id stays NOT NULL everywhere and the quota, the access log
-- and the delete path all keep working unchanged. Nobody can sign in as it:
-- github_id here is not numeric, and every real account is created from a
-- numeric GitHub id.
INSERT INTO users (id, github_id, login, name, avatar_url, created_at, updated_at)
VALUES ('00000000-0000-0000-0000-000000000001', 'anonymous', 'anonymous', '匿名', '', now(), now())
ON CONFLICT (github_id) DO NOTHING;

-- A fuse, not a quota. Anonymous writing is held down by a short link lifetime
-- and by rate limiting; this only stops the process if both of those have
-- already failed, and it is deliberately far above normal use.
INSERT INTO plans (id, name, max_resources, max_storage, is_default, created_at)
VALUES ('00000000-0000-0000-0000-000000000002', 'anonymous', 100000, 21474836480, FALSE, now())
ON CONFLICT (name) DO NOTHING;
-- Raised from 10 GiB when quick shares could last a month instead of half an
-- hour. Only from the old value, so an operator's own setting stays.
UPDATE plans SET max_storage = 21474836480, updated_at = now()
WHERE name = 'anonymous' AND max_storage = 10737418240;

INSERT INTO user_plans (user_id, plan_id, granted_at)
SELECT '00000000-0000-0000-0000-000000000001', id, now() FROM plans WHERE name = 'anonymous'
ON CONFLICT (user_id, plan_id) DO NOTHING;

CREATE TABLE IF NOT EXISTS sessions (
  id UUID PRIMARY KEY,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  token_hash TEXT NOT NULL UNIQUE,
  csrf_hash TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_expiry_idx ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS resources (
  id UUID PRIMARY KEY,
  owner_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  filename TEXT NOT NULL DEFAULT '',
  content_key TEXT NOT NULL DEFAULT '',
  content_size BIGINT NOT NULL DEFAULT 0 CHECK (content_size >= 0),
  content_type TEXT NOT NULL,
  content_encoding TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);
-- The content a resource holds now is its current version. version counts the
-- saves that changed the content; version_at is when this one was saved, which
-- updated_at is not - that moves with a rename too. restored_from names the
-- version this content was brought back from, if it was. content_sha256 lets a
-- save that changes nothing be told apart without reading the stored object;
-- rows from before it have none, and their next save is simply a new version.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE resources ADD COLUMN IF NOT EXISTS version_at TIMESTAMPTZ;
ALTER TABLE resources ADD COLUMN IF NOT EXISTS restored_from INTEGER;
ALTER TABLE resources ADD COLUMN IF NOT EXISTS content_sha256 TEXT NOT NULL DEFAULT '';
UPDATE resources SET version_at = updated_at WHERE version_at IS NULL;
-- A resource the operator has taken down: its links deliver nothing and no
-- new ones can be made; its owner sees the reason and may delete it.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS taken_down_at TIMESTAMPTZ;
ALTER TABLE resources ADD COLUMN IF NOT EXISTS takedown_reason TEXT NOT NULL DEFAULT '';
-- A quick share made while signed in: the creator's own, listed with their
-- resources and read only, until expires_at, when it is deleted - its access
-- log stays. NULL for everything else, which is what keeping one sets it to.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS resources_expiry_idx ON resources(expires_at) WHERE expires_at IS NOT NULL;
-- An account's resources, with what its usage is summed from, so the sum
-- every write takes under the account lock is read from the index alone.
DROP INDEX IF EXISTS resources_owner_idx;
CREATE INDEX IF NOT EXISTS resources_owner_usage_idx ON resources(owner_id) INCLUDE (id, content_size, expires_at);
-- An end-to-end encrypted resource (docs/encryption.md): sealed_key is its
-- content key wrapped by the account key, sealed_meta its name, filename and
-- type encrypted with the content key. Its name and filename columns stay
-- empty and its content is ciphertext the service cannot read.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS sealed_key BYTEA;
ALTER TABLE resources ADD COLUMN IF NOT EXISTS sealed_meta BYTEA;
-- The labels its owner put on a resource, in plain text even on an encrypted
-- one. One spelling per account: a tag differing only in case is the same tag.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS tags TEXT[] NOT NULL DEFAULT '{}';
-- A resource moved to the trash: invisible to lists, links and MCP,
-- kept for TrashRetention so its owner can restore it, and still counted
-- toward the account's quota until it is permanently deleted or ages out.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS resources_deleted_idx ON resources(owner_id, deleted_at DESC) WHERE deleted_at IS NOT NULL;

-- Nested folders for organizing an account's resources. Folder names are kept
-- in plain text (like tags) so hierarchy, breadcrumbs, and moves work server-side.
-- Deleting a folder cascades to descendant folders; resources inside are moved
-- to trash with folder_id cleared before deletion.
CREATE TABLE IF NOT EXISTS folders (
  id UUID PRIMARY KEY,
  owner_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  parent_id UUID REFERENCES folders(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS folders_owner_parent_idx ON folders(owner_id, parent_id);
CREATE UNIQUE INDEX IF NOT EXISTS folders_root_name_idx ON folders(owner_id, lower(name)) WHERE parent_id IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS folders_child_name_idx ON folders(owner_id, parent_id, lower(name)) WHERE parent_id IS NOT NULL;

ALTER TABLE resources ADD COLUMN IF NOT EXISTS folder_id UUID REFERENCES folders(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS resources_owner_folder_idx ON resources(owner_id, folder_id) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS resources_owner_folder_created_idx ON resources(owner_id, folder_id, created_at DESC, id DESC) WHERE deleted_at IS NULL;
-- Durable deletion intents and uncertain publications. The
-- prune deletes them again. Keys are made new for every write, so none of
-- these can come back into use. not_before defers deletion until a presigned
-- URL for the key can no longer overwrite it.
CREATE TABLE IF NOT EXISTS blob_garbage (
  key TEXT PRIMARY KEY,
  since TIMESTAMPTZ NOT NULL,
  not_before TIMESTAMPTZ
);
ALTER TABLE blob_garbage ADD COLUMN IF NOT EXISTS not_before TIMESTAMPTZ;
-- An uncertain publication holds this account's row lock until its outcome
-- is visible. The UUID survives deletion of the account.
ALTER TABLE blob_garbage ADD COLUMN IF NOT EXISTS wait_owner UUID;
-- Remote resources - an address fetched again on every access, with no
-- content of their own - are no longer kept. Those left are removed with
-- their links; their access log stays, as it does for any deleted resource.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM information_schema.columns
             WHERE table_schema = current_schema() AND table_name = 'resources' AND column_name = 'origin_url') THEN
    DELETE FROM resources WHERE origin_url <> '';
    ALTER TABLE resources DROP COLUMN origin_url;
  END IF;
END $$;

-- Independently addressable versions. No automatic age or quota pruning.
CREATE TABLE IF NOT EXISTS resource_versions (
  resource_id UUID NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
  version INTEGER NOT NULL,
  content_key TEXT NOT NULL,
  content_size BIGINT NOT NULL CHECK (content_size >= 0),
  content_type TEXT NOT NULL,
  content_encoding TEXT NOT NULL DEFAULT '',
  content_sha256 TEXT NOT NULL DEFAULT '',
  restored_from INTEGER,
  saved_at TIMESTAMPTZ NOT NULL,
  replaced_at TIMESTAMPTZ NOT NULL,
  -- The filename the resource had while this was its content. Only a
  -- restore reads it, and only when the current name would misname what
  -- comes back: an image restored over a video.
  filename TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (resource_id, version)
);
ALTER TABLE resource_versions ADD COLUMN IF NOT EXISTS filename TEXT NOT NULL DEFAULT '';
-- An encrypted version keeps the encrypted name, filename and type it had.
ALTER TABLE resource_versions ADD COLUMN IF NOT EXISTS sealed_meta BYTEA;
CREATE INDEX IF NOT EXISTS resource_versions_replaced_idx ON resource_versions(replaced_at);

CREATE TABLE IF NOT EXISTS links (
  id UUID PRIMARY KEY,
  resource_id UUID NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
  name TEXT NOT NULL DEFAULT '',
  token_ciphertext BYTEA NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  max_uses INTEGER NOT NULL DEFAULT 0 CHECK (max_uses >= 0),
  used_count INTEGER NOT NULL DEFAULT 0 CHECK (used_count >= 0),
  expires_at TIMESTAMPTZ,
  revoked_at TIMESTAMPTZ,
  last_used_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL,
  -- When the current terms began: set when they are changed, NULL until then,
  -- when they began with the link. Expiry is counted from here.
  terms_at TIMESTAMPTZ
);
ALTER TABLE links ADD COLUMN IF NOT EXISTS permission TEXT NOT NULL DEFAULT 'read'
  CHECK (permission IN ('read','append','edit'));
ALTER TABLE links ADD COLUMN IF NOT EXISTS terms_at TIMESTAMPTZ;
-- A link to an encrypted resource: sealed_key is the content key wrapped by
-- the link key, which only the address after # carries; owner_key is that
-- link key wrapped by the account key, so its owner can show it again.
ALTER TABLE links ADD COLUMN IF NOT EXISTS sealed_key BYTEA;
ALTER TABLE links ADD COLUMN IF NOT EXISTS owner_key BYTEA;
-- The MCP app a link was made by, as it was named when it made it; empty for
-- a link the owner created on the site.
ALTER TABLE links ADD COLUMN IF NOT EXISTS created_by_app TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS links_resource_idx ON links(resource_id);

-- A quick share made without signing in may be kept by whoever made it, once
-- they sign in: the row's user is the anonymous account, and holding the
-- private result address is the claim. (Rows naming a real account are from
-- before signed-in quick shares became their creator's own; see the move
-- after access_logs.)
CREATE TABLE IF NOT EXISTS paste_claims (
  resource_id UUID PRIMARY KEY REFERENCES resources(id) ON DELETE CASCADE,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS paste_claims_user_idx ON paste_claims(user_id);

-- Names used to be stored with a Chinese placeholder when none was given; the
-- placeholder is now supplied at render time in the reader's language. This
-- clears the ones already written and finds nothing to do after the first run.
UPDATE resources SET name = '' WHERE name IN ('未命名资源', '匿名内容') AND filename = '';

-- An account's master password keyring: the account key, generated in the
-- browser, wrapped twice - by the key the master password derives and by the
-- recovery key - and the salt and cost of that derivation. Neither the
-- password, the recovery key nor the account key itself ever reaches here;
-- what is kept is only good for unwrapping with one of them, in a browser.
-- The version changes on every update, so two devices cannot
-- overwrite each other. lock_minutes is how long an unlocked browser keeps the
-- key while idle.
CREATE TABLE IF NOT EXISTS keyrings (
  user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  kdf TEXT NOT NULL,
  iterations INTEGER NOT NULL,
  salt BYTEA NOT NULL,
  wrapped_by_password BYTEA NOT NULL,
  wrapped_by_recovery BYTEA NOT NULL,
  lock_minutes INTEGER NOT NULL DEFAULT 15,
  version INTEGER NOT NULL DEFAULT 1,
  created_at TIMESTAMPTZ NOT NULL,
  password_at TIMESTAMPTZ NOT NULL,
  recovery_at TIMESTAMPTZ NOT NULL
);

-- The ways an account is signed in to: a GitHub or Google account, by the
-- provider's own stable ID (GitHub's numeric user ID, Google's sub). One of
-- each provider per account, and one account per provider identity: a second
-- one is linked from the account page, never merged by matching anything.
-- login, name and avatar_url are what the provider last said; the account's
-- own copy in users follows the GitHub identity when there is one.
CREATE TABLE IF NOT EXISTS user_identities (
  provider TEXT NOT NULL,
  subject TEXT NOT NULL,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  login TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL DEFAULT '',
  avatar_url TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  last_used_at TIMESTAMPTZ,
  PRIMARY KEY (provider, subject),
  UNIQUE (user_id, provider)
);
-- Every account from before had exactly its GitHub identity. The anonymous
-- account's github_id is not numeric and is left out, so nobody signs in as it.
INSERT INTO user_identities (provider, subject, user_id, login, name, avatar_url, created_at, last_used_at)
SELECT 'github', github_id, id, login, name, avatar_url, created_at, last_signed_in_at
FROM users WHERE github_id ~ '^[0-9]+$'
ON CONFLICT DO NOTHING;
-- users.github_id stays as the GitHub identity's copy, for the admin
-- interface; an account signed up with Google has none.
ALTER TABLE users ALTER COLUMN github_id DROP NOT NULL;

-- One row per data export, kept only as long as the rate window needs it.
CREATE TABLE IF NOT EXISTS account_exports (
  id UUID PRIMARY KEY,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS account_exports_user_idx ON account_exports(user_id, created_at);

CREATE TABLE IF NOT EXISTS access_logs (
  id UUID PRIMARY KEY,
  -- The log outlives what it describes. owner_id says who may read the row and
  -- resource_name/resource_file say what was reached, so deleting a resource
  -- does not take its history with it.
  owner_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  resource_id UUID,
  resource_name TEXT NOT NULL DEFAULT '',
  resource_file TEXT NOT NULL DEFAULT '',
  link_id UUID,
  link_name TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL,
  remote_ip TEXT NOT NULL DEFAULT '',
  remote_addr TEXT NOT NULL DEFAULT '',
  host TEXT NOT NULL DEFAULT '',
  query TEXT NOT NULL DEFAULT '',
  proto TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  referer TEXT NOT NULL DEFAULT '',
  forwarded TEXT NOT NULL DEFAULT '',
  x_forwarded_for TEXT NOT NULL DEFAULT '',
  cf_connecting_ip TEXT NOT NULL DEFAULT '',
  cf_ray TEXT NOT NULL DEFAULT '',
  content_length TEXT NOT NULL DEFAULT '',
  tls BOOLEAN NOT NULL DEFAULT FALSE,
  method TEXT NOT NULL,
  path TEXT NOT NULL,
  status SMALLINT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  -- A refusal repeated by the same caller, or a run of answers that sent no
  -- content, folds into one row rather than dropping: hits counts the
  -- attempts and first_at holds when the run began, so occurred_at stays the
  -- most recent one.
  hits INTEGER NOT NULL DEFAULT 1 CHECK (hits > 0),
  first_at TIMESTAMPTZ NOT NULL,
  occurred_at TIMESTAMPTZ NOT NULL,
  -- Which version of the content was delivered. A refusal delivered nothing
  -- and has none.
  resource_version INTEGER,
  -- Where the caller was, as the proxy in front estimated it from their IP
  -- at the time: an address changes hands, so it cannot be looked up later.
  -- country is an ISO 3166-1 alpha-2 code; empty when nobody said.
  country TEXT NOT NULL DEFAULT '',
  region TEXT NOT NULL DEFAULT '',
  city TEXT NOT NULL DEFAULT ''
);
ALTER TABLE access_logs ADD COLUMN IF NOT EXISTS resource_version INTEGER;
ALTER TABLE access_logs ADD COLUMN IF NOT EXISTS country TEXT NOT NULL DEFAULT '';
ALTER TABLE access_logs ADD COLUMN IF NOT EXISTS region TEXT NOT NULL DEFAULT '';
ALTER TABLE access_logs ADD COLUMN IF NOT EXISTS city TEXT NOT NULL DEFAULT '';
-- What the caller's address counts as when rows are folded: an IPv4 address,
-- or the /64 of an IPv6 one. Empty on rows from before it was kept.
ALTER TABLE access_logs ADD COLUMN IF NOT EXISTS remote_key TEXT NOT NULL DEFAULT '';
-- resource_id and link_id once cascaded to NULL when what they name was
-- deleted, which rewrote every row a resource had ever been reached through,
-- in one statement. The rows carry their own names and owner, and an id that
-- names nothing any more joins to nothing, so the references are plain ids.
ALTER TABLE access_logs DROP CONSTRAINT IF EXISTS access_logs_resource_id_fkey;
ALTER TABLE access_logs DROP CONSTRAINT IF EXISTS access_logs_link_id_fkey;
-- Which version each link last delivered. Partial, so rows from before
-- versions were recorded, and refusals, cost it nothing.
CREATE INDEX IF NOT EXISTS access_logs_delivered_idx ON access_logs(link_id, occurred_at DESC) WHERE resource_version IS NOT NULL;
DROP INDEX IF EXISTS access_logs_fold_idx;
CREATE INDEX IF NOT EXISTS access_logs_fold_key_idx ON access_logs(link_id, remote_key, occurred_at DESC) WHERE link_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS access_logs_owner_idx ON access_logs(owner_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS access_logs_resource_idx ON access_logs(resource_id, occurred_at DESC);
CREATE INDEX IF NOT EXISTS access_logs_time_idx ON access_logs(occurred_at DESC);

-- Signed-in quick shares used to stay anonymous, bound to their creator only
-- for an explicit save. Those still live become the creator's own, with the
-- visits already recorded; the rest expire as before. Finds nothing after the
-- first run.
WITH moved AS (
  UPDATE resources r SET owner_id = pc.user_id, expires_at = live.until
  FROM paste_claims pc,
       LATERAL (SELECT MAX(l.expires_at) AS until FROM links l
                WHERE l.resource_id = pc.resource_id AND l.revoked_at IS NULL AND l.expires_at > now()) live
  WHERE pc.resource_id = r.id AND r.owner_id = '00000000-0000-0000-0000-000000000001'
    AND pc.user_id <> '00000000-0000-0000-0000-000000000001' AND live.until IS NOT NULL
  RETURNING r.id, r.owner_id
), logs AS (
  UPDATE access_logs a SET owner_id = moved.owner_id FROM moved WHERE a.resource_id = moved.id
)
DELETE FROM paste_claims pc USING moved WHERE pc.resource_id = moved.id;

-- The access log copied the same placeholders; see the resources update above.
UPDATE access_logs SET link_name = '' WHERE link_name = '未命名分享';
UPDATE access_logs SET resource_name = '' WHERE resource_name IN ('未命名资源', '匿名内容') AND resource_file = '';

-- Every change made through the admin interface, append only. Targets are
-- plain text rather than references, so the record outlives what it names.
CREATE TABLE IF NOT EXISTS admin_audit (
  id UUID PRIMARY KEY,
  at TIMESTAMPTZ NOT NULL,
  key_id TEXT NOT NULL,
  action TEXT NOT NULL,
  target_type TEXT NOT NULL,
  target_id TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  remote_ip TEXT NOT NULL DEFAULT ''
);
-- target_label is what the target was called when the change was made, so
-- the record still names it after it is gone; detail carries structured
-- facts about the change as JSON, apart from the operator's own reason.
ALTER TABLE admin_audit ADD COLUMN IF NOT EXISTS target_label TEXT NOT NULL DEFAULT '';
ALTER TABLE admin_audit ADD COLUMN IF NOT EXISTS detail JSONB;
CREATE INDEX IF NOT EXISTS admin_audit_at_idx ON admin_audit(at DESC);
CREATE INDEX IF NOT EXISTS admin_audit_target_idx ON admin_audit(target_id, at DESC);

-- Retire personal credentials, including non-expiring tokens. MCP uses
-- separate OAuth grants and tokens.
DROP TABLE IF EXISTS api_tokens;
DROP TABLE IF EXISTS device_grants;

-- The authorization server for MCP clients (OAuth 2.1). A client is either
-- one that registered itself (RFC 7591), id 'pmc_...', or one named by the
-- https address of its metadata document, kept here as fetched and read
-- again once the copy is old. Neither kind has a secret: every client is
-- public and proves itself with PKCE.
CREATE TABLE IF NOT EXISTS oauth_clients (
  id TEXT PRIMARY KEY,
  kind TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '',
  client_uri TEXT NOT NULL DEFAULT '',
  redirect_uris TEXT[] NOT NULL,
  request_ip TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  fetched_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS oauth_clients_created_idx ON oauth_clients(created_at);

-- One consent: an account let one client in, with these scopes, for this
-- resource. Each consent is its own grant, so two installs of one client
-- are two rows, revoked one at a time. The grant carries its one
-- authorization code (as a hash) until it is exchanged; expires_at is set
-- only while the code is unexchanged and cleared once the grant is active.
CREATE TABLE IF NOT EXISTS oauth_grants (
  id UUID PRIMARY KEY,
  user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  client_id TEXT NOT NULL REFERENCES oauth_clients(id) ON DELETE CASCADE,
  client_name TEXT NOT NULL DEFAULT '',
  scope TEXT NOT NULL,
  resource TEXT NOT NULL,
  redirect_uri TEXT NOT NULL,
  code_hash TEXT UNIQUE,
  code_challenge TEXT NOT NULL,
  code_expires_at TIMESTAMPTZ NOT NULL,
  code_used_at TIMESTAMPTZ,
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ,
  last_used_at TIMESTAMPTZ,
  last_used_ip TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS oauth_grants_user_idx ON oauth_grants(user_id, created_at DESC);
CREATE INDEX IF NOT EXISTS oauth_grants_client_idx ON oauth_grants(client_id);
CREATE INDEX IF NOT EXISTS oauth_grants_expiry_idx ON oauth_grants(expires_at);

-- The tokens of a grant, as hashes. kind is 'access' or 'refresh'. Access
-- tokens expire after an hour; refresh tokens stay valid until rotated or
-- revoked. A spent refresh token stays marked so replay ends the grant.
CREATE TABLE IF NOT EXISTS oauth_tokens (
  token_hash TEXT PRIMARY KEY,
  grant_id UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
  kind TEXT NOT NULL,
  scope TEXT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ,
  used_at TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS oauth_tokens_grant_idx ON oauth_tokens(grant_id);
CREATE INDEX IF NOT EXISTS oauth_tokens_expiry_idx ON oauth_tokens(expires_at);
ALTER TABLE oauth_grants ALTER COLUMN expires_at DROP NOT NULL;
ALTER TABLE oauth_tokens ALTER COLUMN expires_at DROP NOT NULL;
DELETE FROM oauth_grants WHERE expires_at IS NOT NULL AND expires_at <= now();
UPDATE oauth_grants SET expires_at = NULL WHERE code_used_at IS NOT NULL AND expires_at IS NOT NULL;
UPDATE oauth_tokens SET expires_at = NULL WHERE kind = 'refresh' AND expires_at IS NOT NULL;
UPDATE oauth_grants SET scope = 'mcp' WHERE scope <> 'mcp';
UPDATE oauth_tokens SET scope = 'mcp' WHERE scope <> 'mcp';

-- Pending and recently committed direct-to-object-storage uploads. Each row
-- reserves the account's quota under a staging/<id> key until committed or
-- pruned, and records the commit result so network retries are idempotent and
-- never delete a published object. owner_id is not cascading so deleting an
-- account never drops tracking of staging objects before cleanup finishes.
CREATE TABLE IF NOT EXISTS staged_uploads (
  id UUID PRIMARY KEY,
  owner_id UUID,
  purpose TEXT NOT NULL,
  resource_id UUID NOT NULL,
  staging_key TEXT NOT NULL UNIQUE,
  size BIGINT NOT NULL CHECK (size > 0),
  sha256 TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  committed_at TIMESTAMPTZ,
  committed_resource_id UUID,
  committed_version INTEGER NOT NULL DEFAULT 0,
  committed_new_version BOOLEAN NOT NULL DEFAULT FALSE,
  committed_trimmed INTEGER NOT NULL DEFAULT 0,
  staging_cleaned_at TIMESTAMPTZ
);
ALTER TABLE staged_uploads DROP CONSTRAINT IF EXISTS staged_uploads_owner_id_fkey;
ALTER TABLE staged_uploads ALTER COLUMN owner_id DROP NOT NULL;
ALTER TABLE staged_uploads ADD COLUMN IF NOT EXISTS staging_cleaned_at TIMESTAMPTZ;
CREATE INDEX IF NOT EXISTS staged_uploads_owner_idx ON staged_uploads(owner_id) WHERE committed_at IS NULL;
CREATE INDEX IF NOT EXISTS staged_uploads_expiry_idx ON staged_uploads(expires_at);

CREATE INDEX IF NOT EXISTS resources_content_key_idx ON resources(content_key);
CREATE INDEX IF NOT EXISTS resource_versions_content_key_idx ON resource_versions(content_key);

-- Immutable bodies referenced by either a head or a historical version.
-- Keep bytes out of resource listings and never publish these keys to S3.
CREATE TABLE IF NOT EXISTS inline_bodies (
  key TEXT PRIMARY KEY CHECK (key LIKE 'pg:%'),
  body BYTEA NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 65536)
);

-- A content key owns one immutable base and an ordered tail. A full save
-- transfers both to history, while a new key starts with an empty tail.
ALTER TABLE resources ADD COLUMN IF NOT EXISTS version_message VARCHAR(200) NOT NULL DEFAULT '';
ALTER TABLE resource_versions ADD COLUMN IF NOT EXISTS version_message VARCHAR(200) NOT NULL DEFAULT '';
ALTER TABLE resources ADD COLUMN IF NOT EXISTS read_generation UUID NOT NULL DEFAULT gen_random_uuid();
ALTER TABLE resources ADD COLUMN IF NOT EXISTS append_bytes BIGINT NOT NULL DEFAULT 0;
ALTER TABLE resource_versions ADD COLUMN IF NOT EXISTS append_bytes BIGINT NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS content_appends (
  content_key TEXT NOT NULL,
  start_byte BIGINT NOT NULL CHECK (start_byte >= 0),
  revision INTEGER NOT NULL,
  body BYTEA NOT NULL CHECK (octet_length(body) BETWEEN 1 AND 65536),
  PRIMARY KEY(content_key, start_byte)
);

-- Charge the current and historical tails until their bytes are actually
-- retired. The empty scope is the deployment, other scopes are account IDs.
ALTER TABLE content_appends ADD COLUMN IF NOT EXISTS owner_id UUID;
CREATE TABLE IF NOT EXISTS append_usage (
  scope TEXT PRIMARY KEY,
  entries BIGINT NOT NULL DEFAULT 0 CHECK (entries >= 0),
  bytes BIGINT NOT NULL DEFAULT 0 CHECK (bytes >= 0)
);
CREATE OR REPLACE FUNCTION release_append_usage() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT 1 FROM removed WHERE owner_id IS NOT NULL) THEN
    UPDATE append_usage SET entries=entries-d.n,bytes=bytes-d.b
    FROM (SELECT count(*) n,sum(octet_length(body)) b FROM removed WHERE owner_id IS NOT NULL) d
    WHERE scope='';
    UPDATE append_usage SET entries=entries-d.n,bytes=bytes-d.b
    FROM (SELECT owner_id,count(*) n,sum(octet_length(body)) b FROM removed GROUP BY owner_id) d
    WHERE scope=d.owner_id::text;
  END IF;
  RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS release_append_usage ON content_appends;
CREATE TRIGGER release_append_usage AFTER DELETE ON content_appends
REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION release_append_usage();

-- Receipts outlive replacement of the base. Never repeat a timed-out
-- request merely because another writer has since replaced the document.
CREATE TABLE IF NOT EXISTS append_receipts (
  resource_id UUID NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
  request_id UUID NOT NULL,
  digest TEXT NOT NULL,
  revision INTEGER NOT NULL,
  end_byte BIGINT NOT NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY (resource_id, request_id)
);
CREATE INDEX IF NOT EXISTS append_receipts_created_idx ON append_receipts(created_at);

-- Compaction can free tail slots many times during one receipt lifetime.
-- Count receipts separately, including pre-upgrade rows and cascade deletes.
CREATE TABLE IF NOT EXISTS append_receipt_usage (
  singleton BOOLEAN PRIMARY KEY CHECK (singleton),
  entries BIGINT NOT NULL CHECK (entries >= 0)
);
INSERT INTO append_receipt_usage
SELECT true,count(*) FROM append_receipts
HAVING NOT EXISTS (SELECT FROM append_receipt_usage)
ON CONFLICT DO NOTHING;
CREATE OR REPLACE FUNCTION release_receipts() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF EXISTS (SELECT FROM removed) THEN
    UPDATE append_receipt_usage SET entries=entries-(SELECT count(*) FROM removed);
  END IF;
  RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS release_receipts ON append_receipts;
CREATE TRIGGER release_receipts AFTER DELETE ON append_receipts
REFERENCING OLD TABLE AS removed FOR EACH STATEMENT EXECUTE FUNCTION release_receipts();

CREATE OR REPLACE FUNCTION reset_append_bytes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_TABLE_NAME = 'resources' THEN
    IF NEW.version <> OLD.version OR NEW.sealed_key IS DISTINCT FROM OLD.sealed_key THEN
      NEW.read_generation := gen_random_uuid();
    END IF;
  END IF;
  NEW.append_bytes := 0;
  RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS reset_head_tail ON resources;
CREATE TRIGGER reset_head_tail BEFORE UPDATE OF content_key ON resources
FOR EACH ROW WHEN (OLD.content_key <> NEW.content_key) EXECUTE FUNCTION reset_append_bytes();
DROP TRIGGER IF EXISTS reset_version_tail ON resource_versions;
CREATE TRIGGER reset_version_tail BEFORE UPDATE OF content_key ON resource_versions
FOR EACH ROW WHEN (OLD.content_key <> NEW.content_key) EXECUTE FUNCTION reset_append_bytes();

-- Keep the deletion intent across crashes, including deletes by FK cascade.
-- A regular save has already filed the previous head as a historical version.
CREATE OR REPLACE FUNCTION queue_retired_content() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'UPDATE' AND TG_TABLE_NAME = 'resources' THEN
    IF EXISTS (SELECT 1 FROM resource_versions WHERE resource_id = OLD.id
               AND version = OLD.version AND content_key = OLD.content_key) THEN
      RETURN NULL;
    END IF;
  END IF;
  IF OLD.content_key LIKE 'd2:%' THEN
    -- FK cascades on resource deletion already reclaim all its storage.
    INSERT INTO d2_gc(resource_id)
    SELECT resource_id FROM d2_roots d JOIN resources r ON r.id=d.resource_id
    WHERE root=OLD.content_key ON CONFLICT(resource_id) DO UPDATE SET ticket=gen_random_uuid();
    RETURN NULL;
  END IF;
  IF OLD.append_bytes > 0 THEN
    DELETE FROM content_appends WHERE content_key = OLD.content_key;
  END IF;
  IF OLD.content_key LIKE 'pg:%' THEN
    DELETE FROM inline_bodies WHERE key = OLD.content_key;
    RETURN NULL;
  END IF;
  IF EXISTS (SELECT FROM d2_packs WHERE key=OLD.content_key) THEN
    RETURN NULL;
  END IF;
  INSERT INTO blob_garbage(key, since) VALUES (OLD.content_key, now())
  ON CONFLICT (key) DO UPDATE SET since = EXCLUDED.since;
  RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS queue_resource_delete ON resources;
CREATE TRIGGER queue_resource_delete AFTER DELETE ON resources
FOR EACH ROW WHEN (OLD.content_key <> '') EXECUTE FUNCTION queue_retired_content();
DROP TRIGGER IF EXISTS queue_version_delete ON resource_versions;
CREATE TRIGGER queue_version_delete AFTER DELETE ON resource_versions
FOR EACH ROW WHEN (OLD.content_key <> '') EXECUTE FUNCTION queue_retired_content();
DROP TRIGGER IF EXISTS queue_resource_replace ON resources;
CREATE TRIGGER queue_resource_replace AFTER UPDATE OF content_key ON resources
FOR EACH ROW WHEN (OLD.content_key <> '' AND OLD.content_key <> NEW.content_key) EXECUTE FUNCTION queue_retired_content();
DROP TRIGGER IF EXISTS queue_version_replace ON resource_versions;
CREATE TRIGGER queue_version_replace AFTER UPDATE OF content_key ON resource_versions
FOR EACH ROW WHEN (OLD.content_key <> '' AND OLD.content_key <> NEW.content_key) EXECUTE FUNCTION queue_retired_content();

-- Short-lived routing for reads which already selected the old snapshot.
-- Never stores a second copy of the content.
CREATE TABLE IF NOT EXISTS compacted_keys (
  old_key TEXT PRIMARY KEY,
  new_key TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL
);

-- One bounded pass across all instances. A lost worker needs no manual unlock.
CREATE TABLE IF NOT EXISTS append_sweep (
  singleton BOOLEAN PRIMARY KEY CHECK (singleton),
  next_run TIMESTAMPTZ NOT NULL,
  last_key TEXT NOT NULL
);
INSERT INTO append_sweep VALUES(true,'-infinity','') ON CONFLICT DO NOTHING;
CREATE INDEX IF NOT EXISTS resources_tail_idx ON resources(content_key) WHERE append_bytes>0;
CREATE INDEX IF NOT EXISTS versions_tail_idx ON resource_versions(content_key) WHERE append_bytes>0;

-- Attribution is kept with the bounded receipt, independently of compaction.
-- Revoking an app must not erase deduplication or transfer its authorship.
ALTER TABLE append_receipts ADD COLUMN IF NOT EXISTS agent_id UUID;
ALTER TABLE append_receipts ADD COLUMN IF NOT EXISTS instance_id UUID;
ALTER TABLE append_receipts ADD COLUMN IF NOT EXISTS generation UUID;
ALTER TABLE append_receipts ADD COLUMN IF NOT EXISTS start_byte BIGINT;
CREATE INDEX IF NOT EXISTS append_authors_idx ON append_receipts(resource_id,generation,end_byte) WHERE agent_id IS NOT NULL;

-- A mutable reference can point elsewhere on retry, even after a purge.
-- Keep only the resolved UUID until the retry window closes, with no FK
-- to resources and no copy of names, URLs or file contents.
CREATE TABLE IF NOT EXISTS agent_append_targets (
 grant_id UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
 request_id UUID NOT NULL,
 resource_id UUID NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
 PRIMARY KEY(grant_id, request_id)
);
CREATE INDEX IF NOT EXISTS agent_append_targets_created_idx ON agent_append_targets(created_at);

-- Older direct UUID calls only have a receipt. Bind live requests without
-- extending their retry window. Original receipts can still replay even if
-- a legacy client used one request on multiple resources.
INSERT INTO agent_append_targets(grant_id, request_id, resource_id, created_at)
SELECT DISTINCT ON (r.agent_id, r.request_id) r.agent_id, r.request_id, r.resource_id, r.created_at
FROM append_receipts r JOIN oauth_grants g ON g.id = r.agent_id
WHERE r.created_at >= now() - interval '24 hours'
  AND NOT EXISTS (SELECT FROM agent_append_targets t WHERE t.grant_id = r.agent_id AND t.request_id = r.request_id)
ORDER BY r.agent_id, r.request_id, r.created_at DESC, r.resource_id
ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS agent_offsets (
 grant_id UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
 resource_id UUID NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
 instance_id UUID NOT NULL,
 generation UUID NOT NULL,
 position BIGINT NOT NULL CHECK(position>=0),
 PRIMARY KEY(grant_id,resource_id,instance_id)
);
CREATE INDEX IF NOT EXISTS agent_offsets_resource_idx ON agent_offsets(resource_id);

-- NULL is an explicit account-wide grant. Deleting a project must revoke
-- the grant and its tokens, never promote the grant to account-wide.
ALTER TABLE oauth_grants ADD COLUMN IF NOT EXISTS folder_id UUID REFERENCES folders(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS oauth_grants_folder_idx ON oauth_grants(folder_id) WHERE folder_id IS NOT NULL;

CREATE OR REPLACE FUNCTION project_folders(account UUID, root_id UUID)
RETURNS SETOF UUID LANGUAGE sql STABLE AS $$
  WITH RECURSIVE tree AS (
    SELECT id FROM folders WHERE owner_id=account AND id=root_id
    UNION
    SELECT f.id FROM folders f JOIN tree t ON f.parent_id=t.id WHERE f.owner_id=account
  )
  SELECT id FROM tree
$$;

-- Only links issued through a project grant follow the project boundary.
ALTER TABLE links ADD COLUMN IF NOT EXISTS project_id UUID;
CREATE INDEX IF NOT EXISTS links_project_idx ON links(project_id) WHERE project_id IS NOT NULL AND revoked_at IS NULL;

-- Conversion parts are private reservations. Expiry cleanup removes the
-- object and its metadata. Only the owner can atomically publish a batch.
CREATE TABLE IF NOT EXISTS conversion_parts (
 resource_id uuid NOT NULL REFERENCES resources(id) ON DELETE CASCADE,
 version int NOT NULL,
 batch uuid NOT NULL,
 head text NOT NULL,
 base int NOT NULL,
 source text NOT NULL,
 sealing boolean NOT NULL,
 key text NOT NULL UNIQUE REFERENCES blob_garbage(key) ON DELETE CASCADE,
 n bigint NOT NULL CHECK(n>0),
 digest text NOT NULL,
 typ text NOT NULL,
 encoding text NOT NULL,
 filename text NOT NULL,
 meta bytea,
 PRIMARY KEY(resource_id,version)
);
CREATE INDEX IF NOT EXISTS conversion_batch_versions ON conversion_parts(resource_id,batch,version);
