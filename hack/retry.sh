#!/usr/bin/env bash
# retry.sh ATTEMPTS COMMAND [ARGS...]
#
# Runs COMMAND until it succeeds, at most ATTEMPTS times, waiting 15 s, 30 s,
# 60 s, then 120 s between tries. The release workflows wrap every cosign
# signing call in it: Sigstore's public Rekor log sometimes answers a burst of
# uploads with HTTP 500 ("unexpected result from transparency log"), and one
# such answer used to fail a 45-minute release after its images were pushed.
# A retried `cosign sign` at worst adds a second valid signature.
set -uo pipefail
attempts=$1
shift
delay=15
for ((i = 1; ; i++)); do
  "$@" && exit 0
  status=$?
  if ((i >= attempts)); then
    echo "retry.sh: giving up after $i attempts: $*" >&2
    exit "$status"
  fi
  echo "retry.sh: attempt $i/$attempts failed (exit $status); retrying in ${delay}s" >&2
  sleep "$delay"
  ((delay < 120)) && delay=$((delay * 2))
done
