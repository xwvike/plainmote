#!/bin/bash
# Use a dedicated private directory per deployment. Never rotate manual sets.
set -euo pipefail
umask 077
export LC_ALL=C
root=${PMBACKUP_ROOT:?set an absolute path to a dedicated backup directory}
keep=${PMBACKUP_KEEP:-0}
reserve=${PMBACKUP_RESERVE_KIB:-2097152}
[[ $root == /* && $root != / && -d $root && ! -L $root ]] || exit 2
[[ $keep =~ ^(0|[2-9]|[1-9][0-9]{1,3})$ && $reserve =~ ^[0-9]{1,12}$ ]] || exit 2
cd -- "$root"
exec 9>.daily.lock
flock -n 9 || { echo 'backup already running' >&2; exit 1; }
shopt -s nullglob
sets=()
for d in daily-*; do
  if [[ $d =~ ^daily-[0-9]{8}T[0-9]{6}Z$ && -d $d && ! -L $d ]]; then sets+=("$d"); fi
done
# An estimate only. Use a separate volume or a quota for a hard bound.
last=0
if (( ${#sets[@]} )); then last=$(du -sk "${sets[-1]}" | awk '{print $1}'); fi
available=$(df -Pk . | awk 'END {print $4}')
if (( available < 10#$reserve + last )); then echo 'insufficient backup headroom' >&2; exit 1; fi
dest="daily-$(date -u +%Y%m%dT%H%M%SZ)"
pmbackup create "$dest"
pmbackup check "$dest" >/dev/null
if (( keep == 0 )); then exit 0; fi
# Stop before rotation on clock rollback, key changes or corrupted sets.
if (( ${#sets[@]} )) && [[ $dest < ${sets[-1]} ]]; then echo 'clock moved backwards' >&2; exit 1; fi
for d in "${sets[@]}"; do pmbackup check "$d" >/dev/null; done
for ((i=0; i<=${#sets[@]}-keep; i++)); do
  d=${sets[i]}
  rm -- "$d"/manifest.mac "$d"/manifest.json "$d"/database.dump "$d"/*.blob
  rmdir -- "$d"
done
