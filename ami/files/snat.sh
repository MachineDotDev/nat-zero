#!/bin/sh
set -eu

# Emit a line to stdout (routed to journal+console by snat.service) and also to
# any non-primary active serial console device so ec2:GetConsoleOutput captures
# it even if /dev/console is bound to tty0 instead of ttyAMA0/ttyS0.
emit_console_line() {
  line="$1"
  printf '%s\n' "$line"
  if [ -r /sys/class/tty/console/active ]; then
    active=$(cat /sys/class/tty/console/active)
    last=""
    for dev in $active; do
      last="$dev"
    done
    for dev in $active; do
      case "$dev" in
        ttyS*|ttyAMA*|hvc*)
          if [ "$dev" != "$last" ] && [ -w "/dev/$dev" ]; then
            printf '%s\n' "$line" > "/dev/$dev" 2>/dev/null || true
          fi
          ;;
      esac
    done
  fi
}

on_exit() {
  status=$?
  if [ "$status" -ne 0 ]; then
    fail_ts=$(date -u +%s 2>/dev/null || printf '0')
    emit_console_line "NAT_ZERO_SNAT_FAILED ts=$fail_ts exit_code=$status"
  fi
}
trap on_exit EXIT

# Resolve a primary kernel interface name from candidate names or altnames.
# AL2023's amazon-ec2-net-utils sets deterministic altnames by EC2 device index
# (device-number-0.0 / device-number-0 for public ENI, device-number-1.0 /
# device-number-1 for private ENI). Local netlink resolution takes ~1ms with no
# IMDS or AWS API calls and works across Nitro generations (e.g. t4g ens5/ens6,
# c8gn ens34/ens35).
resolve_iface_once() {
  for cand in "$@"; do
    # Modern iproute2 (AL2023+) resolves both primary names and altnames via `dev`.
    if line=$(ip -o link show dev "$cand" 2>/dev/null); then
      name=${line#*: }
      name=${name%%:*}
      name=${name%%@*}
      if [ -n "$name" ]; then
        printf '%s\n' "$name"
        return 0
      fi
    fi

    # Fallback: scan `ip -o link show` for `altname <cand>` if iproute2 does
    # not resolve altnames directly via `dev`.
    name=$(
      ip -o link show 2>/dev/null | awk -v cand="$cand" '
        {
          for (i = 1; i < NF; i++) {
            if ($i == "altname") {
              val = $(i + 1)
              sub(/\\$/, "", val)
              if (val == cand) {
                n = $2
                sub(/:$/, "", n)
                sub(/@.*/, "", n)
                print n
                exit
              }
            }
          }
        }
      '
    )
    if [ -n "$name" ]; then
      printf '%s\n' "$name"
      return 0
    fi
  done
  return 1
}

# Succeeds on attempt 1 (~1ms) in the normal case; retries briefly only if
# ec2net is still finishing altname setup for a secondary ENI.
resolve_iface() {
  attempt=0
  while [ "$attempt" -lt 25 ]; do
    if name=$(resolve_iface_once "$@"); then
      printf '%s\n' "$name"
      return 0
    fi
    attempt=$((attempt + 1))
    sleep 0.2
  done
  return 1
}

if [ -n "${NAT_PUBLIC_IFACE:-}" ]; then
  if ! resolved=$(resolve_iface "$NAT_PUBLIC_IFACE"); then
    echo "Missing expected public interface: $NAT_PUBLIC_IFACE" >&2
    exit 1
  fi
  NAT_PUBLIC_IFACE="$resolved"
elif ! NAT_PUBLIC_IFACE=$(resolve_iface device-number-0.0 device-number-0 ens5); then
  echo "Missing expected public interface (tried: device-number-0.0 device-number-0 ens5)" >&2
  exit 1
fi

if [ -n "${NAT_PRIVATE_IFACE:-}" ]; then
  if ! resolved=$(resolve_iface "$NAT_PRIVATE_IFACE"); then
    echo "Missing expected private interface: $NAT_PRIVATE_IFACE" >&2
    exit 1
  fi
  NAT_PRIVATE_IFACE="$resolved"
elif ! NAT_PRIVATE_IFACE=$(resolve_iface device-number-1.0 device-number-1 ens6); then
  echo "Missing expected private interface (tried: device-number-1.0 device-number-1 ens6)" >&2
  exit 1
fi

if [ "$NAT_PUBLIC_IFACE" = "$NAT_PRIVATE_IFACE" ]; then
  echo "Public and private interfaces resolved to the same device: $NAT_PUBLIC_IFACE" >&2
  exit 1
fi

cat > /etc/sysctl.d/99-nat.conf << 'EOF_SYSCTL'
net.ipv4.ip_forward = 1
EOF_SYSCTL
sysctl --system > /dev/null

cat > /etc/sysconfig/iptables << EOF_IPTABLES
*filter
:INPUT DROP [0:0]
:FORWARD DROP [0:0]
:OUTPUT ACCEPT [0:0]
-A INPUT -i lo -j ACCEPT
-A INPUT -i $NAT_PRIVATE_IFACE -j ACCEPT
-A INPUT -i $NAT_PUBLIC_IFACE -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
-A FORWARD -i $NAT_PRIVATE_IFACE -o $NAT_PUBLIC_IFACE -j ACCEPT
-A FORWARD -i $NAT_PUBLIC_IFACE -o $NAT_PRIVATE_IFACE -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
COMMIT

*nat
:PREROUTING ACCEPT [0:0]
:INPUT ACCEPT [0:0]
:OUTPUT ACCEPT [0:0]
:POSTROUTING ACCEPT [0:0]
-A POSTROUTING -o $NAT_PUBLIC_IFACE -j MASQUERADE
COMMIT
EOF_IPTABLES

iptables-restore < /etc/sysconfig/iptables

# Verify forwarding and core SNAT rules are active before advertising readiness.
if [ "$(cat /proc/sys/net/ipv4/ip_forward)" != "1" ]; then
  echo "SNAT verification failed: net.ipv4.ip_forward is not enabled" >&2
  exit 1
fi
iptables -t nat -C POSTROUTING -o "$NAT_PUBLIC_IFACE" -j MASQUERADE
iptables -C FORWARD -i "$NAT_PRIVATE_IFACE" -o "$NAT_PUBLIC_IFACE" -j ACCEPT
iptables -C FORWARD -i "$NAT_PUBLIC_IFACE" -o "$NAT_PRIVATE_IFACE" -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT

boot_id=$(cat /proc/sys/kernel/random/boot_id 2>/dev/null || printf 'unknown')
ready_ts=$(date -u +%s 2>/dev/null || printf '0')
echo "Configured SNAT: public=$NAT_PUBLIC_IFACE private=$NAT_PRIVATE_IFACE"
emit_console_line "NAT_ZERO_SNAT_READY ts=$ready_ts boot_id=$boot_id public=$NAT_PUBLIC_IFACE private=$NAT_PRIVATE_IFACE"
