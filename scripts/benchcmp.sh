#!/bin/sh
# Compare this engine with C SQLite on the same workloads.
#
# Usage: scripts/benchcmp.sh [N] [WORKLOAD...]
#   N         number of rows (default 20000)
#   WORKLOAD  any of insert scan scanstream lookup update join group order (default all)
#
# "scan" materialises the Go result set, as the generic Rows API does; "scanstream" reads
# it lazily through QueryStream, which is the like-for-like shape for the C library's
# sqlite3_step loop.
#
# The C program is built against the amalgamation at $SQLITE_SRC, defaulting to
# the 3.54.1 source tree used by the tests.
set -e
cd "$(dirname "$0")/.."
N=${1:-20000}
shift 2>/dev/null || true
WORKLOADS=${*:-"insert scan scanstream lookup update join group order"}
SQLITE_SRC=${SQLITE_SRC:-$HOME/sqlite-src-3540100}
OUT=build/benchcmp
mkdir -p "$OUT"

if [ ! -x "$OUT/benchc" ] || [ "$SQLITE_SRC/sqlite3.c" -nt "$OUT/benchc" ]; then
  echo "building C benchmark" >&2
  cc -O2 -I"$SQLITE_SRC" -o "$OUT/benchc" scripts/benchcmp/c/benchc.c \
    "$SQLITE_SRC/sqlite3.c" -lpthread -ldl -lm
fi
# The Go program links the library, so rebuild it every time; the build cache
# makes this quick.
echo "building Go benchmark" >&2
go build -o "$OUT/benchcmp" ./scripts/benchcmp

printf '%-8s %12s %12s %8s\n' workload "C ns" "Go ns" "ratio"
for w in $WORKLOADS; do
  c=$("$OUT/benchc" "$w" "$OUT/c.db" "$N")
  g=$("$OUT/benchcmp" "$w" "$OUT/go.db" "$N")
  printf '%-8s %12s %12s %8s\n' "$w" "$c" "$g" \
    "$(awk -v a="$g" -v b="$c" 'BEGIN { printf "%.1fx", a/b }')"
done
rm -f "$OUT"/*.db "$OUT"/*.db-wal "$OUT"/*.db-shm
