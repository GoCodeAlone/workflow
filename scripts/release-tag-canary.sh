#!/usr/bin/env bash
set -euo pipefail
if [[ $# != 1 || ( "$1" != verify && "$1" != create ) ]]; then
  echo 'canary refused' >&2
  exit 1
fi
# Pin the compiled source transitively to this governed executable's digest.
printf '%s  %s\n' '5651fbcaff0f2f1c4707091251f25d96cede942fddd1d06c68515f2b97112223' 'scripts/release-tag-canary.go' | sha256sum --check --status
exec env GOWORK=off GO111MODULE=off GOTOOLCHAIN=local go run ./scripts/release-tag-canary.go "$1"
