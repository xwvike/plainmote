# Local small-text storage comparison

2026-12-18, baseline f1c9b43. PostgreSQL 18 and RustFS 1.0.1 from compose.dev.yaml, over loopback. Use the development stack only. The opt-in test creates isolated database schemas and random object keys, then deletes its test accounts and schemas.

```sh
docker compose -f compose.dev.yaml up -d --wait postgres rustfs
docker compose -f compose.dev.yaml run --rm --no-deps rustfs-init
PLAINMOTE_TEST_DATABASE_URL='postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable' \
PLAINMOTE_TEST_RUSTFS=1 go test -count=5 -v ./internal/store -run '^TestLocalStorageLoad$'
```

Four workers share an account, each with a separate Markdown file. Each run verifies 200 full reads including metadata lookup, then 200 saves including versioning, quota checks and history cleanup. Synthetic lowercase ASCII text changes by one byte per save. The table reports the median of five runs for each metric. Latencies are milliseconds.

| Size | Backend | Read/s | Read p50 / p95 | Save/s | Save p50 / p95 |
|---|---|---:|---:|---:|---:|
| 1 KiB | RustFS | 6137 | 0.54 / 0.73 | 325 | 12.00 / 15.19 |
| 1 KiB | PostgreSQL | 7230 | 0.44 / 0.56 | 488 | 7.80 / 9.47 |
| 64 KiB | RustFS | 3223 | 1.00 / 2.39 | 294 | 12.80 / 17.31 |
| 64 KiB | PostgreSQL | 3521 | 0.87 / 1.95 | 385 | 10.03 / 12.35 |

After the 64 KiB burst the inline table, indexes and TOAST occupied about 13.4 MiB for 2.75 MiB of live bodies (four heads plus ten versions each). This is allocated space before accounting for later reuse. It excludes WAL, other tables and backups. The 1 KiB run occupied about 320 KiB. Use bounded batches and monitor database disk headroom. Whole-body replacement still incurs write amplification. These short runs measure storage calls, not public network latency, steady-state load or production capacity.

## Single-file append bursts

Baseline d936105. Start the same local stack as above. Keep PostgreSQL otherwise idle because WAL positions cover the whole cluster.

```sh
PLAINMOTE_TEST_DATABASE_URL='postgres://plainmote:plainmote@127.0.0.1:54329/plainmote?sslmode=disable' \
PLAINMOTE_TEST_RUSTFS=1 PLAINMOTE_APPEND_LOAD=1 go test -count=3 -v ./internal/store -run '^TestLocalAppendLoad$'
```

Four writers share one RustFS-backed Markdown file. The test disconnects the object client for writes, 4 KiB incremental catch-up and 200 empty polls, then checks the entire file against commit order. Three-run medians, timings in ms, allocated relation sizes including indexes and TOAST in KiB.

| Message | Count | Writes/s | Write p50 / p95 | Page p95 | Empty p95 | WAL MiB | Tail KiB | Receipts KiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 64 B | 1024 | 492 | 7.86 / 9.53 | 0.45 | 0.18 | 2.01 | 400 | 488 |
| 1 KiB | 1024 | 496 | 7.83 / 8.96 | 0.38 | 0.21 | 2.95 | 1360 | 488 |
| 8 KiB | 256 | 450 | 8.41 / 10.70 | 0.43 | 0.19 | 2.68 | 2304 | 192 |

A 64 KiB burst of short messages allocated 888 KiB across just two relations. Bound both rows and bytes. Reclaiming the tail leaves receipts until expiration. Compaction also generates WAL and usually frees space for database reuse, without shrinking the filesystem immediately. These are local bursts with sequential measurement phases. They cannot predict VPS throughput or WAL retention.

### With receipt budget and online compaction

The same command now also simulates six minutes of inactivity, merges to RustFS, reuses the cursor, prunes the previous object and checks the result. Three fresh local runs, medians. Allocation is the delta of process-wide Go TotalAlloc during the merge, not RSS or peak memory.

| Tail | Writes/s | Write p95 ms | Append WAL MiB | Merge ms | Merge WAL KiB | Allocated MiB |
|---|---:|---:|---:|---:|---:|---:|
| 1024 × 64 B | 465 | 9.56 | 2.22 | 11.15 | 59 | 0.51 |
| 1024 × 1 KiB | 458 | 9.76 | 3.16 | 28.33 | 59 | 4.28 |
| 256 × 8 KiB | 414 | 11.37 | 2.73 | 43.79 | 87 | 8.27 |

The small-message case exercises the row threshold alone, the largest exercises the byte threshold alone. The initial body is only five bytes. A large existing base increases the cost of fetching, rewriting and verifying the whole object. The extra counter and indexes add write cost. Keep concurrency at one and avoid archiving active files on every burst.

Run the same command with `-run '^TestLocalAppendLargeBase$'` for a 9.75 MiB existing object and four 64 KiB appends. Three local merges of the 10 MiB result took 119–129 ms (median 124 ms) with median cumulative Go allocation of 20.97 MiB. Full bytes were verified after garbage collection. Production network latency, peak resident memory and concurrent application traffic remain unmeasured.
