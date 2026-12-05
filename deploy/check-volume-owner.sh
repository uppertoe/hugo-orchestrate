#!/usr/bin/env bash
#
# check-volume-owner.sh IMAGE: start the orchestrator image on two fresh named
# volumes with no init container, in both mount orders the bundle allows
# (the orchestrator first, or a read-only reader such as Caddy first), and
# check that the orchestrator, running as 65532 with a read-only root, can
# write to both. Needs Docker.

set -euo pipefail

image="${1:?usage: check-volume-owner.sh IMAGE}"
run="orch-vol-$$"
fail() { echo "check-volume-owner: $*" >&2; exit 1; }
cleanup() {
  docker rm -f "$run-reader" >/dev/null 2>&1 || true
  docker volume rm -f "$run-www-a" "$run-work-a" "$run-www-b" "$run-work-b" >/dev/null 2>&1 || true
}
trap cleanup EXIT

writes() { # www-volume work-volume
  docker run --rm --user 65532:65532 --read-only --cap-drop ALL \
    --security-opt no-new-privileges:true --entrypoint /bin/sh \
    -v "$1:/srv/static/www" -v "$2:/srv/static/work" "$image" \
    -c 'touch /srv/static/www/probe /srv/static/work/probe && stat -c "%u:%g" /srv/static/www /srv/static/work'
}

for v in "$run-www-a" "$run-work-a" "$run-www-b" "$run-work-b"; do
  docker volume create "$v" >/dev/null
done

echo "--- the orchestrator mounts the fresh volumes first"
owners="$(writes "$run-www-a" "$run-work-a")" || fail "the orchestrator could not write to fresh volumes"
[ "$(printf '%s\n' "$owners" | sort -u)" = "65532:65532" ] || fail "unexpected owners: $owners"

echo "--- a read-only reader mounts the output volume first, at a path its image lacks"
docker run -d --name "$run-reader" -v "$run-www-b:/srv/www:ro" busybox:1.38.0@sha256:a46257e06c82ad85242d0d38077d0a52d9896389ca60a1a59d3463db586e5fa4 sleep 60 >/dev/null
owners="$(writes "$run-www-b" "$run-work-b")" || fail "the orchestrator could not write after a reader mounted first"
[ "$(printf '%s\n' "$owners" | sort -u)" = "65532:65532" ] || fail "unexpected owners: $owners"

echo "check-volume-owner: OK"
