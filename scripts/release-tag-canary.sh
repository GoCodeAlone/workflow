#!/usr/bin/env bash
set -euo pipefail
if [[ $# != 1 || ( "$1" != verify && "$1" != create ) ]]; then
  echo 'canary refused' >&2
  exit 1
fi
# Pin the compiled source transitively to this governed executable's digest.
printf '%s  %s\n' 'a1828a4ef30909ac440f03fe5070178de66dfb337236745a6ec1d7d281c109f0' 'scripts/release-tag-canary.go' | sha256sum --check --status
exec env GOWORK=off GO111MODULE=off GOTOOLCHAIN=local go run ./scripts/release-tag-canary.go "$1"
