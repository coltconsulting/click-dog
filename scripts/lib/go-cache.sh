#!/usr/bin/env bash
# go-cache.sh FALLBACK_DIR COMMAND [ARG...] — run COMMAND with the Go caches
# every checkout shares, or with private ones where those cannot be written.
#
# `go build` and `go test` already use the user's own GOCACHE and GOMODCACHE.
# Both are safe to share between worktrees and between simultaneous builds:
# modules are stored by version and checked against go.sum, and build entries
# are keyed by a hash of their inputs. A private pair costs 2-4 GB a checkout.
#
# An agent sandbox may only allow writes inside the checkout, so each cache
# that is not writable falls back to FALLBACK_DIR on its own. The sandbox may
# have no network either, so a private module cache is filled from the shared
# one, and only what is missing there is downloaded.
set -euo pipefail

if [[ $# -lt 2 ]]; then
	echo "usage: go-cache.sh FALLBACK_DIR COMMAND [ARG...]" >&2
	exit 2
fi
fallback="$1"
shift

writable() {
	local probe
	[[ "$1" == /* ]] || return 1
	mkdir -p "$1" 2>/dev/null || return 1
	probe="$(mktemp "$1/.click-dog-write-probe.XXXXXX" 2>/dev/null)" || return 1
	rm -f "$probe"
}

# GOTOOLCHAIN=local: asking where the caches are must not download a toolchain.
shared_dir() {
	GOTOOLCHAIN=local go env "$1" 2>/dev/null || true
}

gocache="$(shared_dir GOCACHE)"
if ! writable "$gocache"; then
	gocache="$fallback/go-build"
	mkdir -p "$gocache"
fi

gomodcache="$(shared_dir GOMODCACHE)"
if ! writable "$gomodcache"; then
	if [[ "$gomodcache" == /* && -r "$gomodcache/cache/download" ]]; then
		# Go verifies a toolchain it fetches against the checksum database,
		# which needs the network, so run the one already unpacked there.
		goroot="$(go env GOROOT 2>/dev/null || true)"
		[[ -x "$goroot/bin/go" ]] && export PATH="$goroot/bin:$PATH"
		# The download cache has the layout of a module proxy. "|" moves on to
		# the usual proxies after any error, not only a missing module.
		proxy="$(GOTOOLCHAIN=local go env GOPROXY 2>/dev/null || true)"
		export GOPROXY="file://${gomodcache// /%20}/cache/download|${proxy:-off}"
	fi
	gomodcache="$fallback/go-mod"
	mkdir -p "$gomodcache"
fi

export GOCACHE="$gocache" GOMODCACHE="$gomodcache"
exec "$@"
