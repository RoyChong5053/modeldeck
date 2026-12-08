# Android / Termux autostart

These scripts start modeldeck at boot on a rooted Android device (tested on
LineageOS 15 / LG V35) and keep the LAN address used by one-api stable.

| File | Installed as | Runs as |
| --- | --- | --- |
| `98-modeldeck.sh` | `/data/adb/service.d/98-modeldeck.sh` | root (Magisk late_start) |
| `pin-ip.sh` | `/data/local/tmp/pin-ip.sh` | root, started by `98-modeldeck.sh` |
| `cpu-stat.sh` | `/data/local/tmp/cpu-stat.sh` | root, started by `98-modeldeck.sh` |
| `boot-autostart.sh` | `~/modeldeck/boot-autostart.sh` | Termux user |

## Why

- `service.d` runs before Termux, so it wakes Wi-Fi, re-adds the pinned
  address, and then asks Termux to run `boot-autostart.sh` through
  `com.termux.RUN_COMMAND`. That keeps deck inside the normal app sandbox,
  where it can spawn its model processes.
- The Termux app sandbox cannot read `/proc/stat` or `/proc/loadavg`. The root
  `cpu-stat.sh` loop samples `/proc/stat` and publishes a single percentage in
  `/data/local/tmp/modeldeck-cpu` (world-readable); deck reads it for the WebUI
  gauge and falls back to `uptime` for the load average.
- `pin-ip.sh` re-adds `192.168.100.252/24` to `wlan0` after every reconnect so
  one-api does not have to be reconfigured. Only a DHCP reservation on the
  router fully prevents address conflicts.

## Install

```sh
adb push 98-modeldeck.sh /data/local/tmp/98-modeldeck.sh
adb push pin-ip.sh cpu-stat.sh /data/local/tmp/
adb shell su -c '
  cp /data/local/tmp/98-modeldeck.sh /data/adb/service.d/98-modeldeck.sh
  chmod 755 /data/adb/service.d/98-modeldeck.sh
  chmod 755 /data/local/tmp/pin-ip.sh /data/local/tmp/cpu-stat.sh
'
adb push boot-autostart.sh /data/data/com.termux/files/home/modeldeck/boot-autostart.sh
adb shell su 10185 -c 'chmod 755 /data/data/com.termux/files/home/modeldeck/boot-autostart.sh'
```

Adjust the pinned address in `98-modeldeck.sh`, `pin-ip.sh`, and
`boot-autostart.sh` when moving to a different network.
