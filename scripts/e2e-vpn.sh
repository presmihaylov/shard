#!/usr/bin/env bash
# VPNs end to end on one Linux host: two customers on one daemon, each with a WireGuard network of the same range.
#
#   sudo PROVIDER=gvisor ./scripts/e2e-vpn.sh
#
# It needs a root of its own and no other daemon on the host. Needs: wireguard-tools, dnsmasq-base, jq, curl, python3.
#   PROVIDER   gvisor, runc, sysbox or firecracker (default gvisor)
#   SHARD      the binary to test (default shard); SHARD_ROOT its state (default /var/lib/shard-e2e-vpn), deleted at the end
#   OLD_SHARD  a released binary: a sandbox it made must live through the upgrade
#   TS_KEYS    a file with two Tailscale auth keys, a line each; TS_A and TS_B are the URLs only the first and only the second may open
#   TS_STOP, TS_START  commands that stop and start the far side of the tailnet, for the outage check
set -euo pipefail
export PATH="${PATH}:/usr/sbin:/sbin"
PROVIDER=${PROVIDER:-gvisor}
SHARD=${SHARD:-shard}
SHARD_ROOT=${SHARD_ROOT:-/var/lib/shard-e2e-vpn}
OLD_SHARD=${OLD_SHARD:-}
TS_KEYS=${TS_KEYS:-}
TS_STOP=${TS_STOP:-}
TS_START=${TS_START:-}
IMAGE=${IMAGE:-postgres:16-alpine}
export LAB=${LAB:-/var/lib/shard-vpn-lab}
SELF=$(cd "$(dirname "$0")" && pwd)
LOG=/var/log/shard-e2e-vpn-$PROVIDER.log
# Twelve sandboxes, three a VPN: one may hold 12 lookups, and the host 128.
DEAD="d1-1 d1-2 d1-3 d2-1 d2-2 d2-3 d3-1 d3-2 d3-3 d4-1 d4-2 d4-3"
BOXES="old a b c n $DEAD"
FAILED=0
RAN=$(mktemp)
DAEMON=""
# Firecracker keeps its root on a disk of its own, in this file beside it.
IMAGE_FILE=$SHARD_ROOT.xfs
MARKER=$SHARD_ROOT.e2e-owned

s() { "$SHARD" --root "$SHARD_ROOT" "$@"; }

start() { # binary
  "$1" --root "$SHARD_ROOT" daemon --provider "$PROVIDER" >>"$LOG" 2>&1 </dev/null &
  DAEMON=$!
  for _ in $(seq 120); do
    ! s list >/dev/null 2>&1 || return 0
    sleep 0.5
  done
  echo "the daemon did not start" >&2
  tail -20 "$LOG" >&2
  return 1
}

stop() {
  [ -n "$DAEMON" ] || return 0
  kill "$DAEMON" 2>/dev/null || true
  wait "$DAEMON" 2>/dev/null || true
  DAEMON=""
}

decoy_down() {
  ip route del 10.50.0.1/32 2>/dev/null || true
  [ ! -f "$SHARD_ROOT.decoy" ] || kill "$(cat "$SHARD_ROOT.decoy")" 2>/dev/null || true
  rm -f "$SHARD_ROOT.decoy"
  ip netns del vpndecoy 2>/dev/null || true
}

# forget_fstab drops the one line that is exactly the daemon's for this root, and keeps the file as it is without one.
forget_fstab() {
  local line="$IMAGE_FILE $SHARD_ROOT xfs loop,nofail 0 0" kept
  grep -qxF -- "$line" /etc/fstab || return 0
  kept=$(mktemp /etc/fstab.e2e-vpn.XXXXXX)
  cp -p /etc/fstab "$kept"
  grep -vxF -- "$line" /etc/fstab >"$kept" || [ $? = 1 ]
  mv "$kept" /etc/fstab
}

cleanup() {
  local code=$?
  for box in $BOXES; do s remove --force "$box" >/dev/null 2>&1 || true; done
  for vpn in one two ts-a ts-b dead-1 dead-2 dead-3 dead-4; do s vpn remove --force "$vpn" >/dev/null 2>&1 || true; done
  stop
  decoy_down
  ip link del vpnown 2>/dev/null || true
  "$SELF/e2e-vpn-lab.sh" down || true
  # Only after own_root: everything below is what this script made.
  if mountpoint -q "$SHARD_ROOT"; then umount "$SHARD_ROOT" || code=1; fi
  forget_fstab
  rm -rf --one-file-system "$SHARD_ROOT"
  rm -f "$IMAGE_FILE" "$IMAGE_FILE.part" "$IMAGE_FILE.lock" "$RAN" "$MARKER"
  exit "$code"
}

# own_root refuses a root or a disk image that is here already, unless this script's own mark says an earlier run of it made them.
own_root() {
  local path
  [ ! -f "$MARKER" ] || return 0
  for path in "$SHARD_ROOT" "$IMAGE_FILE" "$IMAGE_FILE.part" "$IMAGE_FILE.lock" "$SHARD_ROOT.decoy"; do
    if [ -e "$path" ]; then
      echo "$path is on this host, and this script did not make it: name another SHARD_ROOT" >&2
      exit 2
    fi
  done
  : >"$MARKER"
}

check() { # what, want (a pattern; ! first for none of it), got
  local ok=1
  echo "$1" >>"$RAN"
  case "$2" in
  !*) [[ "$3" != *"${2#!}"* ]] || ok=0 ;;
  *) [[ "$3" == *"$2"* ]] || ok=0 ;;
  esac
  if [ "$ok" = 1 ]; then
    printf 'PASS  %-62s %s\n' "$1" "$(head -c 70 <<<"$3" | tr '\n' ' ')"
    return 0
  fi
  FAILED=$((FAILED + 1))
  printf 'FAIL  %-62s want %s, got %s\n' "$1" "$2" "$(head -c 200 <<<"$3" | tr '\n' ' ')"
}

# planned prints each check of this file that never ran, and counts it as failed. Its name is compared up to the first variable.
planned() {
  local name
  while IFS= read -r name; do
    grep -qF -- "$name" "$RAN" && continue
    FAILED=$((FAILED + 1))
    printf 'SKIP  %s\n' "$name"
  done < <(sed -nE 's/^ *(check|lacks) "([^"$]+).*/\2/p' "$0")
  printf '==== %s: %s checks ran, %s failed or skipped\n' "$PROVIDER" "$(wc -l <"$RAN")" "$FAILED"
}

lacks() { # what, why this provider has no such check
  echo "$1" >>"$RAN"
  printf 'N/A   %-62s %s\n' "$1" "$2"
}

get() { timeout 60 "$SHARD" --root "$SHARD_ROOT" exec "$1" wget -qO- -T"${3:-15}" "$2" 2>&1 || true; }
status() { s vpn show --format json "$1" | jq -r .status; }
settle() {
  for _ in $(seq 120); do
    [ "$(status "$1")" != connected ] || break
    sleep 0.5
  done
}
up() {
  settle "$1"
  check "connected: vpn $1" "connected " "$(status "$1") $(s vpn show --format json "$1" | jq -r .reason)"
}

# born is the host's process that holds a sandbox and when it started, which a restart changes on every provider.
born() {
  local pid
  pid=$(jq -s --arg name "$1" '.[] | select(.name == $name) | .pid' "$SHARD_ROOT"/sandboxes/*/sandbox.json)
  [ "${pid:-0}" -gt 0 ] && echo "pid $pid, started $(sed 's/.*) //' "/proc/$pid/stat" | cut -d' ' -f20)"
}

# flood asks the silent nameservers from every sandbox that has one, until the marker file in it goes.
flood() {
  local box
  for box in $DEAD; do
    # shellcheck disable=SC2016 # the sandbox expands it
    s exec "$box" sh -c 'touch /tmp/flood; for i in $(seq 14); do
      (while [ -e /tmp/flood ]; do nslookup -type=a "n$i.corp.internal"; done) >/dev/null 2>&1 </dev/null &
    done'
  done
  sleep 6
}
calm() {
  local box
  for box in $DEAD; do s exec "$box" rm -f /tmp/flood; done
  sleep 6
}
answered() { # how many of 20 lookups of B's own network are answered
  # shellcheck disable=SC2016
  s exec b sh -c 'n=0; for i in $(seq 20); do nslookup -type=a web.corp.internal 2>/dev/null | grep -q 10.50.0.1 && n=$((n + 1)); done; echo "$n of 20"'
}

[ "$(id -u)" = 0 ] || { echo "run it as root" >&2; exit 2; }
if pgrep -f 'shard .*daemon' >/dev/null; then
  echo "a shard daemon runs on this host already" >&2
  exit 2
fi
own_root
trap cleanup EXIT
: >"$LOG"
"$SELF/e2e-vpn-lab.sh" up
# An address of the host's own inside the range the VPNs carry, with a server on it.
ip link add vpnown type dummy
ip addr add 10.50.0.200/32 dev vpnown
ip link set vpnown up
echo "==== $PROVIDER on $(uname -r) $(uname -m), ufw $(ufw status 2>/dev/null | sed -n 's/^Status: //p' | grep . || echo absent)"

if [ -n "$OLD_SHARD" ]; then
  start "$OLD_SHARD"
  "$OLD_SHARD" --root "$SHARD_ROOT" policy create --allow example.com before >/dev/null
  "$OLD_SHARD" --root "$SHARD_ROOT" create --name old --policy before "$IMAGE" >/dev/null 2>&1
  # The port the VPN forwarder would take, unless the old release has VPNs and took it.
  forward=30023
  [ -z "$(ss -Hltn 'sport = :30023')" ] || forward=30123
  "$OLD_SHARD" --root "$SHARD_ROOT" port add --public old "$forward:80" >/dev/null
  before=$(born old)
  old_vpn=no
  ! "$OLD_SHARD" --root "$SHARD_ROOT" vpn set --type wireguard one <"$LAB/one.conf" >/dev/null 2>&1 || old_vpn=yes
  stop
fi
start "$SHARD"
if [ -n "$OLD_SHARD" ]; then
  check "a sandbox of $("$OLD_SHARD" version 2>/dev/null | sed -n 1p) still runs, not restarted" "$before" "$(born old)"
  check "its public forward still listens" "0.0.0.0:$forward" "$(ss -Hltn "sport = :$forward")"
  if [ "$old_vpn" = yes ]; then
    up one
    check "a VPN the old release stored has no owner" null "$(s vpn show --format json one | jq .owner)"
  else
    lacks "a VPN the old release stored has no owner" "it has no VPNs"
  fi
  check "and its policy still opens what it did" "Example Domain" "$(get old http://example.com)"
  check "and still blocks the rest" "!<title>" "$(get old http://example.org 5)"
  check "the old sandbox takes a VPN without a restart" PRIVATE-one "$(
    s vpn set --type wireguard one <"$LAB/one.conf" >/dev/null
    s policy create --allow example.com --allow vpn:one before >/dev/null
    s vpn grant old one >/dev/null
    settle one
    get old http://10.50.0.1:8080/
  )"
fi

s vpn set --type wireguard one <"$LAB/one.conf" >/dev/null
s vpn set --type wireguard two <"$LAB/two.conf" >/dev/null
check "a second vpn with the same key is refused, and the other not named" "!vpn one" "$(s vpn set --type wireguard copy <"$LAB/one.conf" 2>&1 || true)"
vpn_a="--vpn one" vpn_b="--vpn two" rules_a="" rules_b=""
if [ -n "$TS_KEYS" ]; then
  sed -n 1p "$TS_KEYS" | s vpn set --type tailscale --hostname "e2e-$PROVIDER-a" ts-a >/dev/null
  sed -n 2p "$TS_KEYS" | s vpn set --type tailscale --hostname "e2e-$PROVIDER-b" ts-b >/dev/null
  rm -f "$TS_KEYS"
  vpn_a+=" --vpn ts-a" vpn_b+=" --vpn ts-b" rules_a="--allow vpn:ts-a" rules_b="--allow vpn:ts-b"
fi
# shellcheck disable=SC2086 # the flags are words
s policy create --allow any --allow vpn:one $rules_a pa >/dev/null
# shellcheck disable=SC2086
s policy create --allow any --allow vpn:two $rules_b pb >/dev/null
s policy create --allow any --allow dns open >/dev/null
# shellcheck disable=SC2086
s create --name a $vpn_a --policy pa "$IMAGE" >/dev/null 2>&1
# shellcheck disable=SC2086
s create --name b $vpn_b --policy pb "$IMAGE" >/dev/null 2>&1
s create --name c --policy pa "$IMAGE" >/dev/null 2>&1
s create --name n --vpn two --policy open "$IMAGE" >/dev/null 2>&1
up one
up two

check "A opens its network on 8080" PRIVATE-one "$(get a http://10.50.0.1:8080/)"
check "A opens its network on 80" PRIVATE-one "$(get a http://10.50.0.1/)"
check "A opens it by name" PRIVATE-one "$(get a http://web.corp.internal:8080/)"
check "A opens it by a name of one label" "!PRIVATE-two" "$(get a http://web:8080/ 5)"
if [ -d "$LAB/pg" ]; then
  check "A queries PostgreSQL by name" 42 "$(s exec a psql -h db.corp.internal -U postgres -tAc 'select 42' 2>&1 || true)"
fi
check "B opens the same address on its own network" PRIVATE-two "$(get b http://10.50.0.1:8080/)"
check "B opens the same name on its own network" PRIVATE-two "$(get b http://web.corp.internal:8080/)"
check "A still has the internet" "Example Domain" "$(get a http://example.com)"
check "C, with A's policy and no grant, opens nothing" "!PRIVATE" "$(get c http://10.50.0.1:8080/ 5)"
check "C cannot resolve the name" "bad address" "$(get c http://web.corp.internal:8080/ 5)"
check "N, with a grant and allow any, opens nothing" "!PRIVATE" "$(get n http://10.50.0.1:8080/ 5)"

python3 "$SELF/e2e-vpn-http.py" HOST 10.50.0.200:8080 >/dev/null 2>&1 &
own=$!
sleep 1
check "the host's own address stays closed" "!PRIVATE" "$(get a http://10.50.0.200:8080/ 5)"
check "and by a name the VPN gives it" "!PRIVATE" "$(get a http://host.corp.internal:8080/ 5)"
kill "$own"
check "the cloud's address stays closed by a name of the VPN" "server returned error" "$(get a http://cloud.corp.internal/ 5; echo server returned error)"
check "an address outside the routes stays closed by name" "!PRIVATE" "$(get a http://away.corp.internal:8080/ 5)"

get a http://asked-by-a.corp.internal/ 3 >/dev/null
get b http://asked-by-b.corp.internal/ 3 >/dev/null
get c http://asked-by-c.corp.internal/ 3 >/dev/null
check "A's nameserver saw A's name" asked-by-a "$(cat "$LAB/one.dns.log")"
check "A's nameserver saw no name of B or C" "!asked-by-[bc]" "$(sed 's/asked-by-[bc]/asked-by-[bc]/' "$LAB/one.dns.log")"
check "B's nameserver saw no name of A or C" "!asked-by-[ac]" "$(sed 's/asked-by-[ac]/asked-by-[ac]/' "$LAB/two.dns.log")"

# One customer's four VPNs, whose nameservers never answer, against the one healthy VPN of another.
for n in 1 2 3 4; do
  s vpn set --type wireguard "dead-$n" <"$LAB/dead-$n.conf" >/dev/null
  s policy create --allow "vpn:dead-$n" "pd$n" >/dev/null
  # Firecracker sets the whole disk aside, 10 GiB by default, and needs more than the 2 GiB of its swap file.
  for m in 1 2 3; do s create --disk 3GiB --name "d$n-$m" --vpn "dead-$n" --policy "pd$n" "$IMAGE" >/dev/null; done
  settle "dead-$n"
done
check "with nothing else going on, B's lookups are answered" "20 of 20" "$(answered)"
flood
check "without owners, four silent VPNs take B's lookups" "!20 of 20" "$(answered)"
for n in 1 2 3 4; do s vpn owner "dead-$n" acme >/dev/null; done
s vpn owner two globex >/dev/null
sleep 6
check "with owners, B's lookups are all answered" "20 of 20" "$(answered)"
check "and A, whose VPN has no owner, still opens its network by name" PRIVATE-one "$(get a http://web.corp.internal:8080/)"
calm
s vpn set --type wireguard two <"$LAB/two.conf" >/dev/null
settle two
check "a replaced VPN keeps its owner" globex "$(s vpn show --format json two | jq -r .owner)"
for box in $DEAD; do s remove --force "$box" >/dev/null; done
for n in 1 2 3 4; do s vpn remove "dead-$n" >/dev/null; done

if [ -n "$TS_KEYS" ]; then
  up ts-a
  up ts-b
  check "Tailscale: A opens what only A may" PRIVATE "$(get a "$TS_A" 20)"
  check "Tailscale: B opens what only B may" PRIVATE "$(get b "$TS_B" 20)"
  check "Tailscale: A cannot open B's" "!PRIVATE" "$(get a "$TS_B" 5)"
  check "Tailscale: B cannot open A's" "!PRIVATE" "$(get b "$TS_A" 5)"
  check "Tailscale: C opens nothing" "!PRIVATE" "$(get c "$TS_A" 5)"
  identity=$(s vpn show --format json ts-a | jq -c .identity)
fi

timeout 40 "$SHARD" --root "$SHARD_ROOT" exec a wget -qO- -T30 http://10.50.0.1:8080/slow >"$LAB/slow" 2>&1 &
slow=$!
sleep 4
s vpn ungrant a one >/dev/null
began=$(date +%s)
wait "$slow" || true
check "an ungrant ends an open connection at once" yes "$([ $(($(date +%s) - began)) -le 2 ] && grep -q tick "$LAB/slow" && echo yes || echo no)"
check "and A opens nothing after it" "!PRIVATE" "$(get a http://10.50.0.1:8080/ 5)"
s vpn remove --force one >/dev/null
s vpn ungrant old one >/dev/null 2>&1 || true
s vpn set --type wireguard one <"$LAB/one.conf" >/dev/null
s vpn grant a one >/dev/null
check "the first connection waits for a tunnel made this second" PRIVATE-one "$(get a http://10.50.0.1:8080/)"
check "a grant works on the running sandbox" PRIVATE-one "$(get a http://10.50.0.1:8080/)"
s policy create --allow any --allow "vpn:one web.corp.internal tcp:8080" pa >/dev/null
check "a rule for one name of the VPN opens it" PRIVATE-one "$(get a http://web.corp.internal:8080/)"
check "and no other port" "!PRIVATE" "$(get a http://web.corp.internal/ 5)"
# shellcheck disable=SC2086
s policy create --allow any --allow vpn:one $rules_a pa >/dev/null

case "$PROVIDER" in
runc | sysbox) lacks "after a pause and a resume" "$PROVIDER has no pause" ;;
*)
  s pause a >/dev/null
  s resume a >/dev/null
  check "after a pause and a resume" PRIVATE-one "$(get a http://10.50.0.1:8080/)"
  ;;
esac
stop
start "$SHARD"
up one
check "a VPN keeps its owner through a daemon restart" globex "$(s vpn show --format json two | jq -r .owner)"
check "after a daemon restart" PRIVATE-one "$(get a http://10.50.0.1:8080/)"
if [ -n "$TS_KEYS" ]; then
  up ts-a
  check "Tailscale: after a daemon restart" PRIVATE "$(get a "$TS_A" 20)"
  check "Tailscale: with the same identity" "$identity" "$(s vpn show --format json ts-a | jq -c .identity)"
fi

# The same address on the host's own network, which a connection that fell out of the tunnel would reach.
ip netns add vpndecoy
ip link add vpndecoy0 type veth peer name d0 netns vpndecoy
ip addr add 198.51.100.1/30 dev vpndecoy0
ip link set vpndecoy0 up
ip -n vpndecoy addr add 198.51.100.2/30 dev d0
ip -n vpndecoy addr add 10.50.0.1/32 dev lo
ip -n vpndecoy link set d0 up
ip -n vpndecoy link set lo up
ip -n vpndecoy route add default via 198.51.100.1
ip route add 10.50.0.1/32 via 198.51.100.2
ip netns exec vpndecoy python3 "$SELF/e2e-vpn-http.py" LEAKED 10.50.0.1:8080 >/dev/null 2>&1 &
echo $! >"$SHARD_ROOT.decoy"
sleep 1
check "the host itself reaches the decoy" LEAKED "$(curl -s -m5 http://10.50.0.1:8080/ || true)"
ip -n vpnlab-one link set wg0 down
check "with the tunnel down nothing falls out of it" "!LEAKED" "$(get a http://10.50.0.1:8080/ 20)"
stop
start "$SHARD"
check "nor after a restart with the tunnel down" "!LEAKED" "$(get a http://10.50.0.1:8080/ 20)"
check "C reaches no decoy either" "!LEAKED" "$(get c http://10.50.0.1:8080/ 5)"
check "a policy saves while the VPN is down" pa "$(s policy create --allow any --allow vpn:one --allow 'vpn:one new.corp.internal tcp:443' --allow 'vpn:gone x.corp.internal' pa 2>&1 || true)"
check "its internet works with the VPN down" "Example Domain" "$(get a http://example.com)"
decoy_down

# The far side comes back, and nobody touches the daemon.
again() { # sandbox, url
  local got=""
  for _ in $(seq 30); do
    got=$(get "$1" "$2" 10)
    [[ "$got" != *PRIVATE* ]] || break
    sleep 3
  done
  echo "$got"
}
ip -n vpnlab-one link set wg0 up
check "WireGuard recovers by itself" PRIVATE-one "$(again a http://10.50.0.1:8080/)"
if [ -n "$TS_KEYS" ] && [ -n "$TS_STOP" ]; then
  # shellcheck disable=SC2086
  s policy create --allow any --allow vpn:one $rules_a pa >/dev/null
  check "Tailscale: after the restarts" PRIVATE "$(again a "$TS_A")"
  $TS_STOP
  check "Tailscale: nothing while the far side is down" "!PRIVATE" "$(get a "$TS_A" 10)"
  $TS_START
  check "Tailscale recovers by itself" PRIVATE "$(again a "$TS_A")"
fi

planned
[ "$FAILED" = 0 ]
