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
