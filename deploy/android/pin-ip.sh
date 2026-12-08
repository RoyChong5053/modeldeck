#!/system/bin/sh
# Keep 192.168.100.252 on wlan0. DHCP normally hands out this address already;
# if it ever hands out a different one, this secondary address keeps the deck
# reachable at the address one-api uses. Runs as root from 98-modeldeck.sh.
while true; do
  if ! ip -o -4 addr show wlan0 2>/dev/null | grep -q '192.168.100.252/24'; then
    ip addr add 192.168.100.252/24 dev wlan0 2>/dev/null || true
  fi
  sleep 20
done
