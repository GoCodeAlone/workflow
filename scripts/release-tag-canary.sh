#!/usr/bin/env bash
set -euo pipefail
if [[ $# != 1 || ( "$1" != verify && "$1" != create ) ]]; then
  echo 'canary refused' >&2
  exit 1
fi
# Pin the compiled source transitively to this governed executable's digest.
printf '%s  %s\n' '2fe58c02b5cdf130e7429a22171f1c99f73806efc18329039611b36149abb6bc' 'scripts/release-tag-canary.go' | sha256sum --check --status
exec env GOWORK=off GO111MODULE=off GOTOOLCHAIN=local go run ./scripts/release-tag-canary.go "$1"
