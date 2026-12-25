#!/usr/bin/env bash
set -euo pipefail
if [[ $# != 1 || ( "$1" != verify && "$1" != create ) ]]; then
  echo 'canary refused' >&2
  exit 1
fi
# Pin the compiled source transitively to this governed executable's digest.
printf '%s  %s\n' '785dac96ce18e13eaed2276fd4d3eac1c11550e7fe5f8576a6bccec24d11fc57' 'scripts/release-tag-canary.go' | sha256sum --check --status
exec env GOWORK=off GO111MODULE=off GOTOOLCHAIN=local go run ./scripts/release-tag-canary.go "$1"
