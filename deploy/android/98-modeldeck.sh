#!/system/bin/sh
# Magisk late_start service (runs as root after system_server is up).
# Re-enable Wi-Fi, pin the LAN address used by one-api, publish CPU usage for
# the sandboxed Termux app, then ask Termux to start modeldeck.
export PATH=/system/bin:/system/xbin:/debug_ramdisk:$PATH

while [ "$(getprop sys.boot_completed)" != "1" ]; do sleep 2; done
sleep 5

svc wifi enable >/dev/null 2>&1 || true

# Root loop that re-adds the pinned address after Wi-Fi reconnects.
if ! pgrep -f /data/local/tmp/pin-ip.sh >/dev/null 2>&1; then
  nohup /data/local/tmp/pin-ip.sh >/dev/null 2>&1 &
fi

# Root loop that publishes CPU usage, since the app sandbox cannot read
# /proc/stat.
if ! pgrep -f /data/local/tmp/cpu-stat.sh >/dev/null 2>&1; then
  nohup /data/local/tmp/cpu-stat.sh >/dev/null 2>&1 &
fi

# Give DHCP a moment to bring wlan0 up, then add the pinned address now.
i=0
while [ $i -lt 30 ]; do
  if ip -o -4 addr show wlan0 2>/dev/null | grep -q 'inet '; then break; fi
  sleep 2
  i=$((i+1))
done
ip addr add 192.168.100.252/24 dev wlan0 2>/dev/null || true

am start-foreground-service --user 0 \
  -n com.termux/com.termux.app.RunCommandService \
  -a com.termux.RUN_COMMAND \
  --es com.termux.RUN_COMMAND_PATH /data/data/com.termux/files/home/modeldeck/boot-autostart.sh \
  --es com.termux.RUN_COMMAND_WORKDIR /data/data/com.termux/files/home/modeldeck \
  --ez com.termux.RUN_COMMAND_BACKGROUND true \
  --es com.termux.RUN_COMMAND_COMMAND_LABEL modeldeck-boot
