#!/data/data/com.termux/files/usr/bin/sh
# Started at boot as the Termux user by /data/adb/service.d/98-modeldeck.sh
# (via Termux RUN_COMMAND). Takes a wake lock and starts deck in the background.
PREFIX=/data/data/com.termux/files/usr
HOME=/data/data/com.termux/files/home
export PREFIX HOME
export PATH="$PREFIX/bin:$PATH"
export LD_LIBRARY_PATH="$PREFIX/lib"
export TMPDIR="$PREFIX/tmp"
mkdir -p "$HOME/.local/state/modeldeck"
exec >>"$HOME/.local/state/modeldeck/boot.log" 2>&1
echo "=== $(date "+%F %T") modeldeck boot ==="
"$PREFIX/bin/termux-wake-lock" 2>/dev/null || true
cd "$HOME/modeldeck" || exit 1
if ./start-termux.sh status >/dev/null 2>&1; then
  echo "deck already running"
else
  ./start-termux.sh bg
fi
