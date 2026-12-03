#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later

# Run-as-user isolation tests on macOS, as root against real local accounts.
#
# The macOS counterpart of `make test-isolation` (a Linux container) and
# `make test-isolation-windows`. It creates the fixture accounts the tests
# expect (test/integration/isolation/Dockerfile: render-a uid 1001 and render-b
# uid 1002, each with a primary group of its own id, both in rendershare gid
# 3000), runs the tests as root, and deletes the accounts again, whatever the
# outcome. The accounts are hidden, have no password and no login shell.
#
# Run it as yourself, not under sudo: the test binary is built as you, so the
# Go build cache stays yours, and the script asks for sudo only to manage the
# accounts and run the binary.
#
# ISOLATION_RUN picks the tests (a go test -run pattern). The default is the
# stall test, which proves the worker reads the CPU time of a task running as
# another account. TEST_FLAGS (default -race) is passed to the build.
#
# Unlike the container, render-a is not put in the root group (wheel on
# macOS), so TestIsolation_SupplementaryGroupsStripsGidZero, which needs that
# membership, does not hold here.

set -euo pipefail

if [[ "$(uname -s)" != Darwin ]]; then
  echo "test-isolation-macos: macOS only; on Linux use make test-isolation" >&2
  exit 1
fi
if [[ $EUID -eq 0 ]]; then
  echo "test-isolation-macos: run as your own user, not under sudo; it asks for sudo itself" >&2
  exit 1
fi

run=${ISOLATION_RUN:-TestIsolation_StallDetectedForOtherAccount}
read -r -a test_flags <<<"${TEST_FLAGS--race}"
repo=$(cd "$(dirname "$0")/.." && pwd)

users=(render-a render-b)
uids=(1001 1002)
share_group=rendershare
share_gid=3000

# Refuse to touch an account, group or id that already exists: the cleanup
# below deletes what this script created, and must never delete anything else.
for i in "${!users[@]}"; do
  if dscl . -read "/Users/${users[$i]}" >/dev/null 2>&1 || dscl . -read "/Groups/${users[$i]}" >/dev/null 2>&1; then
    echo "test-isolation-macos: ${users[$i]} already exists; delete it or run elsewhere" >&2
    exit 1
  fi
  if dscl . -search /Users UniqueID "${uids[$i]}" | grep -q .; then
    echo "test-isolation-macos: uid ${uids[$i]} is taken" >&2
    exit 1
  fi
  if dscl . -search /Groups PrimaryGroupID "${uids[$i]}" | grep -q .; then
    echo "test-isolation-macos: gid ${uids[$i]} is taken" >&2
    exit 1
  fi
done
if dscl . -read "/Groups/$share_group" >/dev/null 2>&1 || dscl . -search /Groups PrimaryGroupID "$share_gid" | grep -q .; then
  echo "test-isolation-macos: group $share_group or gid $share_gid already exists" >&2
  exit 1
fi

work=$(mktemp -d)
created=()

cleanup() {
  local status=$?
  local record
  for ((i = ${#created[@]} - 1; i >= 0; i--)); do
    record=${created[$i]}
    sudo dscl . -delete "$record" || echo "test-isolation-macos: could not delete $record; remove it with: sudo dscl . -delete $record" >&2
  done
  if ((${#created[@]})); then
    sudo dscacheutil -flushcache || true
  fi
  rm -rf "$work"
  exit "$status"
}
trap cleanup EXIT

echo "building the integration test binary"
(cd "$repo" && go test -c ${test_flags[@]+"${test_flags[@]}"} -tags integration -o "$work/integration.test" ./test/integration/)

echo "creating the fixture accounts (sudo)"
sudo -v

created+=("/Groups/$share_group")
sudo dscl . -create "/Groups/$share_group" PrimaryGroupID "$share_gid"
sudo dscl . -create "/Groups/$share_group" RealName "sqi isolation test"
sudo dscl . -create "/Groups/$share_group" Password '*'

for i in "${!users[@]}"; do
  name=${users[$i]} id=${uids[$i]}
  created+=("/Groups/$name")
  sudo dscl . -create "/Groups/$name" PrimaryGroupID "$id"
  sudo dscl . -create "/Groups/$name" RealName "sqi isolation test"
  sudo dscl . -create "/Groups/$name" Password '*'
  created+=("/Users/$name")
  sudo dscl . -create "/Users/$name" UniqueID "$id"
  sudo dscl . -create "/Users/$name" PrimaryGroupID "$id"
  sudo dscl . -create "/Users/$name" UserShell /usr/bin/false
  sudo dscl . -create "/Users/$name" NFSHomeDirectory /var/empty
  sudo dscl . -create "/Users/$name" RealName "sqi isolation test"
  sudo dscl . -create "/Users/$name" IsHidden 1
  sudo dscl . -create "/Users/$name" Password '*'
  sudo dscl . -append "/Groups/$share_group" GroupMembership "$name"
done
sudo dscacheutil -flushcache

echo "running $run as root"
# TMPDIR names the real path: /tmp is a symlink, and sudo drops the user's.
cd "$repo/test/integration"
sudo env TMPDIR=/private/tmp "$work/integration.test" -test.run "$run" -test.v -test.count=1 -test.timeout 15m
