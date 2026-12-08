#!/system/bin/sh
# Publish system-wide CPU utilisation for the Termux app, whose sandbox cannot
# read /proc/stat. Writes a single percentage to /data/local/tmp/modeldeck-cpu.
OUT=/data/local/tmp/modeldeck-cpu
prev_total=0
prev_idle=0
while true; do
  set -- $(awk '/^cpu /{total=0; for(i=2;i<=NF;i++) total+=$i; print total, $5+$6}' /proc/stat)
  total=$1
  idle=$2
  if [ -n "$total" ] && [ "$prev_total" -gt 0 ] && [ "$total" -gt "$prev_total" ]; then
    dt=$((total - prev_total))
    di=$((idle - prev_idle))
    usage=$(awk -v dt="$dt" -v di="$di" 'BEGIN{u=(dt-di)*100/dt; if(u<0)u=0; if(u>100)u=100; printf "%.1f", u}')
    printf '%s\n' "$usage" > "$OUT.tmp" && chmod 644 "$OUT.tmp" && mv "$OUT.tmp" "$OUT"
  fi
  prev_total=$total
  prev_idle=$idle
  sleep 3
done
