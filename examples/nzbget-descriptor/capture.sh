#!/bin/sh
set -eu

[ "${NZBNP_CATEGORY:-}" = ether-descriptor ] || exit 95
[ "${NZBNP_PAUSED:-}" = 1 ] && [ -n "${NZBNP_URL:-}" ] || exit 95
name=${NZBNP_NZBNAME:-}
key=${name#ether-}
key=${key%.nzb}
case "$key" in ''|*[!0-9a-f]*) exit 95 ;; esac
[ "${#key}" -eq 32 ] && [ "$name" = "ether-$key.nzb" ] || exit 95

# The administrator gives this directory only to Ether and NZBGet.
handoff=${ETHER_NZBGET_HANDOFF_DIR:-/handoff}
umask 077
temp=$(mktemp "$handoff/.ether-$key.XXXXXX")
trap 'rm -f -- "$temp"' EXIT
cp -- "$NZBNP_FILENAME" "$temp"
mv -- "$temp" "$handoff/$name"
exit 93
