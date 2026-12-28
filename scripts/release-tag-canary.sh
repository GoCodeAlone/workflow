#!/usr/bin/env bash
set -euo pipefail
if [[ $# != 1 || ( "$1" != verify && "$1" != create ) ]]; then
  echo 'canary refused' >&2
  exit 1
fi
# Pin the compiled source transitively to this governed executable's digest.
printf '%s  %s\n' '362330206003077a53383eef73ae1478effb5c30606df59967edca9cec390c42' 'scripts/release-tag-canary.go' | sha256sum --check --status
exec env GOWORK=off GO111MODULE=off GOTOOLCHAIN=local go run ./scripts/release-tag-canary.go "$1"
