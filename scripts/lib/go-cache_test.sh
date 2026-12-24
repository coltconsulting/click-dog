#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
HELPER="$ROOT/scripts/lib/go-cache.sh"

TMP_DIR="$(mktemp -d)"
trap 'chmod -R u+w "$TMP_DIR"; rm -rf "$TMP_DIR"' EXIT

fail() {
	echo "FAIL: $1" >&2
	exit 1
}

assert_eq() {
	[ "$2" = "$3" ] || fail "$1 (want '$3', got '$2')"
}

FALLBACK="$TMP_DIR/fallback"
# shellcheck disable=SC2016 # expanded by the child shell
SHOW='echo "$GOCACHE $GOMODCACHE"'

# caches BUILD MOD — what a command sees when Go reports these two caches.
caches() {
	GOCACHE="$1" GOMODCACHE="$2" bash "$HELPER" "$FALLBACK" sh -c "$SHOW"
}

# ── writable caches are shared, and nothing private is created ──
assert_eq "writable caches are used as they are" \
	"$(caches "$TMP_DIR/build" "$TMP_DIR/mod")" "$TMP_DIR/build $TMP_DIR/mod"
[ ! -e "$FALLBACK" ] || fail "a private cache was created although the shared ones are writable"
assert_eq "the write probe is removed" "$(find "$TMP_DIR/build" "$TMP_DIR/mod" -type f)" ""

# ── each cache falls back on its own ────────────────────────────
# A path below a regular file cannot be created, even by root (CI containers).
: >"$TMP_DIR/file"
assert_eq "an unwritable build cache falls back" \
	"$(caches "$TMP_DIR/file/build" "$TMP_DIR/mod")" "$FALLBACK/go-build $TMP_DIR/mod"
assert_eq "an unwritable module cache falls back" \
	"$(caches "$TMP_DIR/build" "$TMP_DIR/file/mod")" "$TMP_DIR/build $FALLBACK/go-mod"
[ -d "$FALLBACK/go-build" ] && [ -d "$FALLBACK/go-mod" ] || fail "the private caches were not created"

# ── a private module cache is filled from the shared one ────────
# Read-only and offline, as in an agent sandbox. Root ignores the mode bits.
if [ "$(id -u)" -ne 0 ]; then
	SHARED="$TMP_DIR/shared mod"
	MODULE="cache/download/example.com/m/@v"
	mkdir -p "$SHARED/$MODULE"
	echo '{"Version":"v1.0.0"}' >"$SHARED/$MODULE/v1.0.0.info"
	echo 'module example.com/m' >"$SHARED/$MODULE/v1.0.0.mod"
	chmod a-w "$SHARED"
	(cd "$TMP_DIR" && GOCACHE="$TMP_DIR/build" GOMODCACHE="$SHARED" GOPROXY=off GONOSUMDB='*' \
		bash "$HELPER" "$TMP_DIR/offline" go list -m example.com/m@v1.0.0 >/dev/null) ||
		fail "a module in the shared cache was not available offline"
	[ -f "$TMP_DIR/offline/go-mod/$MODULE/v1.0.0.info" ] || fail "the module did not reach the private cache"
fi

# ── arguments and exit status pass through ──────────────────────
assert_eq "arguments keep their quoting" \
	"$(bash "$HELPER" "$FALLBACK" printf '%s|' "a b" c)" "a b|c|"
status=0
bash "$HELPER" "$FALLBACK" sh -c 'exit 7' || status=$?
assert_eq "the command's exit status is returned" "$status" 7
status=0
bash "$HELPER" "$FALLBACK" >/dev/null 2>&1 || status=$?
assert_eq "a missing command is refused" "$status" 2

# ── no target sets a private Go cache directly ──────────────────
if grep -nE 'GO(MOD)?CACHE=' "$ROOT/Makefile" "$ROOT/Makefile.shared"; then
	fail "a make target sets a Go cache itself; run it through \$(GO_CACHED)"
fi

echo "go cache tests: PASS"
