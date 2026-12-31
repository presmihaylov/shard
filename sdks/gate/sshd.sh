#!/usr/bin/env bash
# Starts the ssh server the gate's ssh-key routes log in to, as the user who runs this, and tells later workflow steps
# where it is. It has a network of its own, as shard never logs in to an address of its own host: start the daemon with
# --egress-allow-private 10.99.0.2/32. Usage: sshd.sh <dir>
set -euo pipefail

dir=$1
mkdir -p "$dir"
touch "$dir/authorized_keys"

sudo ip netns add gate-ssh
sudo ip link add gate-ssh0 type veth peer name eth0 netns gate-ssh
sudo ip addr add 10.99.0.1/24 dev gate-ssh0
sudo ip link set gate-ssh0 up
sudo ip -n gate-ssh addr add 10.99.0.2/24 dev eth0
sudo ip -n gate-ssh link set eth0 up

sudo mkdir -p /run/sshd
sudo ssh-keygen -A
sudo ip netns exec gate-ssh /usr/sbin/sshd -E "$dir/sshd.log" -o PidFile=none -o StrictModes=no \
  -o "AuthorizedKeysFile=$dir/authorized_keys"
timeout 30 sh -c 'until ssh-keyscan -t ed25519 10.99.0.2 2>/dev/null | grep ed25519 >/dev/null; do sleep 0.2; done'

{
  echo "SHARD_GATE_SSH=$(id -un)@10.99.0.2:22"
  echo "SHARD_GATE_SSH_AUTHORIZED_KEYS=$dir/authorized_keys"
} >>"$GITHUB_ENV"
