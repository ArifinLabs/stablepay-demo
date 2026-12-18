#!/usr/bin/env bash
# Prints docs/one-pager.html to docs/ONE-PAGER.pdf with headless Chrome/Edge.
set -euo pipefail
cd "$(dirname "$0")/.."

for b in "${BROWSER:-}" google-chrome chromium chromium-browser \
         "/c/Program Files/Google/Chrome/Application/chrome.exe" \
         "/c/Program Files (x86)/Microsoft/Edge/Application/msedge.exe" \
         "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"; do
  if [ -n "$b" ] && command -v "$b" >/dev/null 2>&1; then BIN="$b"; break; fi
done
: "${BIN:?no Chrome, Chromium or Edge found; set BROWSER=/path/to/browser}"

src="$(pwd)/docs/one-pager.html"
out="$(pwd)/docs/ONE-PAGER.pdf"
if command -v cygpath >/dev/null 2>&1; then src="$(cygpath -w "$src")"; out="$(cygpath -w "$out")"; fi
"$BIN" --headless --disable-gpu --no-pdf-header-footer --print-to-pdf="$out" "file:///${src//\\//}" 2>/dev/null
ls -l docs/ONE-PAGER.pdf
