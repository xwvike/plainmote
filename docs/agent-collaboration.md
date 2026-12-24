# A shared file space for people and apps

Discussion draft, 2026-12-17 · [简体中文](agent-collaboration.zh-CN.md)

These notes record the early design for file collaboration. PlainMote hosts and delivers files and controls access. Apps decide when to run and how to process the files. The [HTTP API](api.md) now supports opt-in personal append and incremental reads. Owners can also allow append or edit on individual text links. Public appends include a visible header. See the [MCP guide](mcp.md) for current tools and permissions.

## Start with an asynchronous handoff

Two apps connect through separate MCP grants on one account. A development tool writes a report to `report.md` and appends its resource ID and version to `discussion.md`. On its next run, a testing tool resumes from its last position, reads that version and appends its findings. If that version has expired, the reader should learn that explicitly. A person can inspect, download or correct the files in the browser.

Folders help organize files. New MCP connections apply across the account. Markdown works for discussion and JSONL for structured events. Both remain usable outside PlainMote. Clients refer to files by resource ID and version and read them on demand.

## Capabilities and permissions

- Start with atomic append and incremental reads. Consider cross-resource change discovery later. Writers send only new bytes. Keep server-recorded attribution and timestamps separate from the file contents.
- Preserve share URLs and existing read-only grants. Distinguish reading, appending and editing. Keep deletion and sharing separate. Decide independently whether appenders may read past content. Validate account-level MCP collaboration before opening writes to external links.
- Distinguish accounts, grants and client instances. Attribute requests to verified grants. A display name supplied by a client cannot establish isolation between instances sharing credentials. Check existing broad write permissions for ways to bypass append restrictions.
- Enforce current authorization, scope and revocation on reads and writes. Treat shared content as data with no authority to grant permissions. Preserve encryption boundaries and start with ordinary UTF-8 text.

## Acceptance scenarios

1. Concurrent appends remain intact and consistently ordered. Retrying a timed-out request with its original ID produces no duplicates. Reusing that ID with a different body fails.
2. Each reader keeps its own cursor across disconnects and archival. Replacement, restoration or expired history explicitly signals a required resync. A stale full save cannot erase a concurrent append.
3. Acknowledge durable commits. Restarts and interrupted or repeated archival preserve acknowledged data. Revocation blocks subsequent access. Measure latency, capacity and recovery for both a single busy file and many quiet files.

## Rollout order — storage before collaboration

Keep the Go service, PostgreSQL and S3-compatible storage without additional services. Test small deployments with roughly 512 MiB of free RAM and 10 GB of free disk shared across the host. Identify the actual database and backup volumes and measure headroom during normal operation and backups.

1. **Baseline and compatibility.** Measure latency, database and WAL growth, peak process memory and object requests. Preserve object keys, versions, quick shares and encrypted paths. Avoid bulk migration.
2. **Internal storage tests.** Use test resources for appends, cursor reads, full downloads, range reads and archive recovery. Bound entry size and cap pending bytes and record counts per account and globally. Start with one archival worker using bounded buffers. Defer body caching.
3. **Release criteria.** Simulate concurrent retries, database restarts, object storage outages and low disk space. Compare full contents and cross-segment reads byte for byte before and after archival. Reject new appends at backlog limits, preserve acknowledged entries and verify catch-up after recovery. Check existing shares and version restores and rehearse backup recovery before exposing MCP tools. Evaluate external link writes separately.

### Proposed storage design

Keep existing object storage and versions for ordinary files. For active logs, start with one PostgreSQL row per append keyed by resource, generation and sequence. Check authorization, assign order, deduplicate and charge quota in one short transaction. Measure account lock contention and quota aggregation before introducing incremental counters with periodic reconciliation.

Readers following the tail fetch only new records. For longer retention, archive contiguous ranges into immutable objects, verify them and publish their index transactionally. Retire old rows once in-flight readers are safe. Bound the backlog with alerts and write limits. Test restoring the database with its referenced objects. Advance logical revisions on every append and schedule history snapshots separately. Preserve size limits, quotas and deletion rules across archival.

Measure append rates, payload sizes, empty polls, retention, actual database usage and acceptable acknowledgment latency before choosing segmentation, rotation or a separate streaming service. Give long-lived documents and growing logs independent lifecycles.

## 2026-12-18 · Storage rollout log

- Read-only baseline. In a sample of 88 ordinary text files, 83 fit within 64 KiB and together occupied less than 0.5 MiB. This describes size, not latency or future load. The unchanged Go suite passed against isolated PostgreSQL test schemas.
- Unify current and historical reads first. Then allow optional PostgreSQL storage of new small UTF-8 text writes separately from listing metadata. Retain version, quota and authorization rules. Object storage stays the default. No bulk migration or cache process.
- Handle frequent appends separately. Replacing small documents still amplifies writes. Test append records and cursors before opening access to apps.

See [Durable Streams](https://durablestreams.com/concepts), [Redpanda tiered storage](https://docs.redpanda.com/streaming/current/manage/tiered-storage/) and [WarpStream batching](https://docs.warpstream.com/warpstream/overview/architecture).
