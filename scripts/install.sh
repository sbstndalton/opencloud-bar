#!/bin/bash
# Copies the built app to ~/Applications and starts it.
set -euo pipefail
cd "$(dirname "$0")/.."
[ -d "build/OpenCloud Bar.app" ] || ./scripts/build-app.sh
mkdir -p "$HOME/Applications"
if pgrep -x OpenCloudBar >/dev/null 2>&1; then
  # Ask politely first: Quit lets a running sync finish its file and save its state.
  osascript -e 'quit app "OpenCloud Bar"' >/dev/null 2>&1 || true
  for _ in $(seq 1 150); do pgrep -x OpenCloudBar >/dev/null 2>&1 || break; sleep 1; done
  if pgrep -x OpenCloudBar >/dev/null 2>&1; then
    # Still running: the user kept it open (files still uploading) or a sync is finishing.
    # Never kill it or replace the bundle under it.
    echo "OpenCloud Bar is still running (it may have uploads waiting or a sync finishing)." >&2
    echo "Quit it from its menu, then run this again. Nothing was installed." >&2
    exit 1
  fi
fi
rm -rf "$HOME/Applications/OpenCloud Bar.app"
cp -R "build/OpenCloud Bar.app" "$HOME/Applications/"
open "$HOME/Applications/OpenCloud Bar.app"
echo "installed ~/Applications/OpenCloud Bar.app (turn on Open at Login from its menu)"
