#!/bin/sh
# Disposable isolated PostgreSQL and S3 service. No deployment credentials.
set -eu
cd "$(dirname "$0")/.."
umask 077
tmp=$(mktemp -d)
name=pm-drill-$(basename "$tmp" | tr '[:upper:].' '[:lower:]-')
cleanup() {
  for id in pg obj; do
    if [ -s "$tmp/$id" ]; then docker rm -fv "$(cat "$tmp/$id")" >/dev/null || true; fi
  done
  if [ -s "$tmp/net" ]; then docker network rm "$(cat "$tmp/net")" >/dev/null || true; fi
  rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 1' INT TERM
case "$(docker info --format '{{.Architecture}}')" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "Unsupported Docker architecture" >&2; exit 1 ;;
esac
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go test -c -o "$tmp/drill" ./cmd/pmbackup
docker network create --internal "$name" >"$tmp/net"
docker run -d --network "$name" --network-alias pg -e POSTGRES_USER=pm -e POSTGRES_PASSWORD=drill-only postgres:17-alpine >"$tmp/pg"
docker run -d --network "$name" --network-alias s3 -e RUSTFS_VOLUMES=/data -e RUSTFS_ADDRESS=0.0.0.0:9000   -e RUSTFS_ACCESS_KEY=plainmote -e RUSTFS_SECRET_KEY=plainmote-secret rustfs/rustfs:1.0.1 >"$tmp/obj"
pg=$(cat "$tmp/pg")
docker exec "$pg" sh -ec '
  for i in $(seq 1 45); do pg_isready -h pg -U pm && break; sleep 1; done
  for db in pair_source pair_target; do createdb -U pm "$db"; done'
docker exec "$(cat "$tmp/obj")" sh -ec '
  for i in $(seq 1 45); do curl -sf http://127.0.0.1:9000/health >/dev/null && break; sleep 1; done
  for b in pair-source pair-target; do
    curl -sf --aws-sigv4 aws:amz:us-east-1:s3 --user plainmote:plainmote-secret -X PUT "http://127.0.0.1:9000/$b"
  done'
docker cp "$tmp/drill" "$pg:/tmp/drill"
docker exec -e PLAINMOTE_BACKUP_LAB=1 "$pg" /tmp/drill -test.v -test.timeout=3m
