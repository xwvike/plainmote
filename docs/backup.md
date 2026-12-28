# Paired PostgreSQL and R2 backups

[简体中文](backup.zh-CN.md) · [Deployment](deployment.md) · [D2](d2.md)

`pmbackup` is an offline operator command for the current main schema and upgraded D2 databases. It never starts the web server, initializes a schema or flips the D2 switch. Pairing yesterday's database with today's live bucket can lose objects removed since the dump.

## Prepare

Install the PostgreSQL client tools matching the server major version on a backup machine with direct database and bucket access. Build with Go 1.25 or newer. The stateless web image does not include these tools.

```sh
go build -trimpath -o /usr/local/bin/pmbackup ./cmd/pmbackup
```

Use a private directory on encrypted storage. Sets contain the database, possible plaintext, ciphertext, object keys and share records. The manifest is authenticated with a dedicated HMAC key derived from the token key. **Archive files are not encrypted.** Encrypt the complete set before copying it off site. Keep the matching `PLAINMOTE_TOKEN_KEY` separately, including older keys after rotation. Never include credentials or environment files in the set. Only restore trusted archives in directories protected from other writers. A database dump contains executable SQL.

| Operation | Required environment variables |
| --- | --- |
| All | `PLAINMOTE_TOKEN_KEY` |
| Create | `DATABASE_URL`, `PLAINMOTE_BLOB_ENDPOINT`, `PLAINMOTE_BLOB_BUCKET`, `PLAINMOTE_BLOB_ACCESS_KEY`, `PLAINMOTE_BLOB_SECRET_KEY` |
| Restore | `RESTORE_DATABASE_URL`, `RESTORE_BLOB_ENDPOINT`, `RESTORE_BLOB_BUCKET`, `RESTORE_BLOB_ACCESS_KEY`, `RESTORE_BLOB_SECRET_KEY` |

Use single-host URLs such as `postgresql://user:password@host:5432/database?sslmode=verify-full` with URL-encoded credentials. Only the `sslmode` query parameter is supported. Use a dedicated application database with the default public schema. The source role needs full logical dump and read privileges. Read access to source objects is sufficient. Restore needs schema creation, bucket listing, conditional writes and readback. Optional `PLAINMOTE_BLOB_REGION` and `RESTORE_BLOB_REGION` default to `auto`. Keep secrets out of command arguments.

## Capture and check

Create a private parent directory first. For upgrades, pause writers, cleanup and packing. Drain direct uploads, encryption conversions, exports and migrations. Rehearse an actual restore before cutover.

```sh
umask 077
set_dir="/srv/pmbackup/manual-$(date -u +%Y%m%dT%H%M%SZ)"
pmbackup create "$set_dir"
pmbackup check "$set_dir"
```

- The read-only transaction, [pg_dump](https://www.postgresql.org/docs/17/app-pgdump.html) and object inventory share a PostgreSQL snapshot. Each published object base and whole D2 pack is downloaded once. PostgreSQL carries inline data, append tails and hot segments. Uncommitted uploads, pending conversion objects and garbage are excluded. Retry unfinished operations. Protect global roles, cluster settings and service secrets separately.
- Local reads reconstruct every retained version, checking available hashes, packs, mappings and share tokens. Without an original whole-body hash the scan establishes a baseline. Only a completed set is renamed from its sibling `.partial-*` directory. Existing destinations are refused. Online backups rely on immutable published keys. R2 has no coordinated PostgreSQL transaction. If concurrent deletion removes a required object, keep older sets and retry. Never restore a partial directory left by a crash.
- Keep `database.dump`, `manifest.json`, `manifest.mac` and every `.blob` file together. Offline `check` authenticates the manifest and verifies every listed file's length and SHA-256. Restore also tests SQL replay, uploads and application reads. Alert on any nonzero exit.

## Anonymous shares

Only anonymous resources with no unrevoked, unexpired link are excluded. Claimed resources, account files with expired shares and pastes with another active link are retained. The raw dump can still contain rows pending cleanup. Never serve the raw dump directly.

If a share has ten minutes left at capture, restoring after five minutes preserves the original token and deadline. Restoring tomorrow removes its anonymous row from the isolated database and skips its upload. Files required at capture must still pass archive authentication. Copies inside older backups persist until those sets are retired. Set retention limits for both local and off-site copies. This policy does not guarantee destruction of all copies at link expiry.

## Restore in isolation

Provision a new, empty database and bucket. Keep production traffic and all application workers disconnected. Restore credentials never fall back to source settings. The command checks the archive before rejecting nonempty targets. Each object uses a conditional create.

```sh
pmbackup restore "$set_dir"
```

1. [pg_restore](https://www.postgresql.org/docs/17/app-pgrestore.html) loads the database in a single transaction without original ownership or ACLs. The tool rechecks the baseline against local files at capture time, then removes ended anonymous shares using the target database clock. Synchronize clocks beforehand.
2. Only remaining referenced objects are uploaded. Every version is read back from the new storage. `content_sha256` describes the capture. `restored_sha256` describes the result after expiry processing and may differ. Repeat with `plainmote verify-storage --expect-sha256 "$RESTORED_SHA256"` against the isolated target. With no shares there is no token record against which to validate the service key.
3. PostgreSQL and the bucket cannot commit atomically. On failure keep the target isolated and provision another empty pair. Never clean up the source to repair the copy. Success does not reopen traffic. Reconcile newer deletions, revocations, tokens, confirmed writes and use counts first. Invalidate stale grants if their current status is uncertain. Never restart legacy writers after D2 activation.

## Daily backups on Linux

Install [backup-daily.sh](../tools/backup-daily.sh) on the backup machine and use a dedicated account, Bash 4.3+, flock and a protected environment file. Schedule the script daily with the existing scheduler. Keep the separate role backup. Test in a disposable directory first. Example non-secret settings follow.

```ini
PMBACKUP_ROOT=/srv/pmbackup/daily
PMBACKUP_RESERVE_KIB=2097152
PMBACKUP_KEEP=2
```

Pre-create this directory for exactly one deployment. The script prevents overlapping runs and estimates required space from the previous set plus 2 GiB of headroom. Use a separate volume or quota for a hard bound. By default `PMBACKUP_KEEP=0` disables deletion. Explicit values from 2 to 9999 enable rotation of managed `daily-TIMESTAMP` directories after the new and prior sets all verify. Archive old sets and change directories before key rotation. Manual and off-site copies have separate retention. Monitor failures and periodically restore from off-site storage.

## Repeatable drill

Run `tools/backup-drill.sh` at the repository root with Docker and Go. The drill uses a private network, PostgreSQL 17 and RustFS without production credentials. It covers concurrent writes during export, legacy inline and tail data, D2 hot and cold reads, expiry and revocation, wrong keys, damaged files, nonempty targets and new writes after recovery. CI runs the same script.
