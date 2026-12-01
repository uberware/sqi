#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Usage: go-mod-download.sh
#
# Runs `go mod download`, retrying a failed attempt, so a transient error from
# the module proxy does not fail a CI job before its build starts.
# GO_MOD_DOWNLOAD_ATTEMPTS (default 3) bounds the attempts; the wait after
# failed attempt n is n × GO_MOD_DOWNLOAD_DELAY seconds (default 10). Exits
# non-zero when every attempt fails. Used by the Go jobs of
# .github/workflows/load-nightly.yml.
set -euo pipefail

attempts=${GO_MOD_DOWNLOAD_ATTEMPTS:-3}
delay=${GO_MOD_DOWNLOAD_DELAY:-10}

for ((n = 1; ; n++)); do
  if go mod download; then
    exit 0
  fi
  if ((n >= attempts)); then
    echo "::error::go mod download failed $attempts times"
    exit 1
  fi
  wait=$((n * delay))
  echo "::warning::go mod download failed (attempt $n of $attempts); retrying in ${wait}s"
  sleep "$wait"
done
