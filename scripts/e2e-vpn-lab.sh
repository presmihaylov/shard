#!/usr/bin/env bash
# The far side of scripts/e2e-vpn.sh: a company network in a netns of its own, which this host reaches only through a VPN.
#
#   sudo ./scripts/e2e-vpn-lab.sh up | down
#
# Two WireGuard servers hold the same range, 10.50.0.0/24, and tell apart who asked by what they answer. Behind each:
# http on 80 and 8080, and a nameserver for corp.internal. The first also runs PostgreSQL when the host has it.
set -euo pipefail
export PATH="${PATH}:/usr/sbin:/sbin"
LAB=${LAB:-/var/lib/shard-vpn-lab}
MARK=made-by-e2e-vpn-lab
SELF=$(cd "$(dirname "$0")" && pwd)

company() { # NAME, public address, number
  local ns="vpnlab-$1" pub="203.0.113.$2" gate="203.0.113.$(($2 - 1))" n=$3
  ip netns add "$ns"
  ip link add "vpnlab$n" type veth peer name pub0 netns "$ns"
  ip addr add "$gate/30" dev "vpnlab$n"
  ip link set "vpnlab$n" up
  ip -n "$ns" addr add "$pub/30" dev pub0
  ip -n "$ns" link set pub0 up
  ip -n "$ns" link set lo up
  ip -n "$ns" route add default via "$gate"

  wg genkey >"$LAB/$1.server"
  wg genkey >"$LAB/$1.client"
  ip -n "$ns" link add wg0 type wireguard
  ip -n "$ns" addr add 10.50.0.1/24 dev wg0
  ip netns exec "$ns" wg set wg0 listen-port 51820 private-key "$LAB/$1.server" peer "$(wg pubkey <"$LAB/$1.client")" allowed-ips 10.50.0.2/32
  ip -n "$ns" link set wg0 up
  cat >"$LAB/$1.conf" <<CONF
[Interface]
PrivateKey = $(cat "$LAB/$1.client")
Address = 10.50.0.2/32
DNS = 10.50.0.1, corp.internal

[Peer]
PublicKey = $(wg pubkey <"$LAB/$1.server")
Endpoint = $pub:51820
AllowedIPs = 10.50.0.0/24
CONF
  ip netns exec "$ns" setsid python3 "$SELF/e2e-vpn-http.py" "$1" 10.50.0.1:80 10.50.0.1:8080 >"$LAB/$1.http.log" 2>&1 </dev/null &
  echo $! >>"$LAB/pids"
  ip netns exec "$ns" setsid dnsmasq --keep-in-foreground --no-resolv --no-hosts --bind-interfaces --listen-address=10.50.0.1 \
    --local=/corp.internal/ --log-queries --log-facility=- --host-record=web.corp.internal,db.corp.internal,10.50.0.1 \
    --host-record=host.corp.internal,10.50.0.200 --host-record=cloud.corp.internal,169.254.169.254 --host-record=away.corp.internal,10.99.0.1 >"$LAB/$1.dns.log" 2>&1 </dev/null &
  echo $! >>"$LAB/pids"
}

# silent is a client config whose tunnel works and whose nameserver is an address nobody has, so no lookup is ever answered.
silent() { # NAME, last number of its address
  wg genkey >"$LAB/$1.client"
  ip netns exec vpnlab-one wg set wg0 peer "$(wg pubkey <"$LAB/$1.client")" allowed-ips "10.50.0.$2/32"
  sed -e "s|^PrivateKey = .*|PrivateKey = $(cat "$LAB/$1.client")|" -e "s|^Address = .*|Address = 10.50.0.$2/32|" \
    -e 's|^DNS = .*|DNS = 10.50.0.99, corp.internal|' "$LAB/one.conf" >"$LAB/$1.conf"
}

postgres() {
  local bin
  bin=$(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | tail -1) || return 0
  [ -n "$bin" ] || return 0
  install -d -o postgres -g postgres "$LAB/pg"
  runuser -u postgres -- "$bin/initdb" -D "$LAB/pg/data" -A trust >/dev/null
  echo "host all all 0.0.0.0/0 trust" >>"$LAB/pg/data/pg_hba.conf"
  ip netns exec vpnlab-one runuser -u postgres -- "$bin/pg_ctl" -D "$LAB/pg/data" -w -l "$LAB/pg/log" \
    -o "-c listen_addresses=10.50.0.1 -c unix_socket_directories=$LAB/pg" start >/dev/null
}

down() {
  [ -e "$LAB" ] || return 0
  [ -f "$LAB/$MARK" ] || { echo "$LAB is on this host, and this script did not make it: name another LAB" >&2; exit 2; }
  if [ -d "$LAB/pg/data" ]; then
    runuser -u postgres -- "$(ls -d /usr/lib/postgresql/*/bin | tail -1)/pg_ctl" -D "$LAB/pg/data" -m immediate stop >/dev/null || true
  fi
  [ ! -f "$LAB/pids" ] || xargs -r kill 2>/dev/null <"$LAB/pids" || true
  ip netns del vpnlab-one 2>/dev/null || true
  ip netns del vpnlab-two 2>/dev/null || true
  rm -rf "$LAB"
}

case "${1:-}" in
up)
  down
  install -d -m 0711 "$LAB"
  : >"$LAB/$MARK"
  umask 077
  company one 2 1
  company two 6 2
  for n in 1 2 3 4; do silent "dead-$n" "1$n"; done
  umask 022
  postgres
  for name in one two; do
    timeout 30 bash -c "until ip netns exec vpnlab-$name ss -Hltn 'sport = :8080' | grep -q .; do sleep 0.1; done"
  done
  ;;
down) down ;;
*) echo "usage: $0 up|down" >&2; exit 2 ;;
esac
