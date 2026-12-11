#!/usr/bin/env bash
# Stands up the become (su) integration target and runs the live test.
#
# The pure-function tests in become_test.go cannot prove the one thing that
# matters here: that pam_unix flushes the tty input queue before reading the
# password, so a blind pre-write hangs and a prompt-driven write works. That
# needs a real su on a PAM-based system.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../../../../.." && pwd)"
image=preflight-become-it
name=preflight-become-it-$$
port="${PREFLIGHT_BECOME_IT_PORT:-2222}"

workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"; docker rm -f "$name" >/dev/null 2>&1 || true' EXIT

key="$workdir/id_ed25519"
ssh-keygen -q -t ed25519 -N '' -f "$key"

mkdir -p "$workdir/ctx"
cp "$key.pub" "$workdir/ctx/authorized_keys"

docker build -q -t "$image" -f "$here/Dockerfile" "$workdir/ctx" >/dev/null
docker run -d --name "$name" -p "127.0.0.1:${port}:22" "$image" >/dev/null

echo "waiting for sshd on 127.0.0.1:${port}..."
for _ in $(seq 1 60); do
  if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
    exec 3<&- 3>&-
    break
  fi
  sleep 0.5
done

PREFLIGHT_BECOME_IT="127.0.0.1:${port}" \
PREFLIGHT_BECOME_IT_KEY="$key" \
  go test "$repo/internal/remote/sftpclient/" -run TestBecomeIntegration -v -count=1
