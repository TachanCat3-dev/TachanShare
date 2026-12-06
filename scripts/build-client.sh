#!/usr/bin/env bash
set -euo pipefail

# Cross-compile TachanShare.exe (Windows 64-bit, pure Go / zero CGO)
# Works on Linux, macOS, or Windows (Git Bash) with Go 1.24+.
# Optionally pass FFMPEG_BIN=/path/to/ffmpeg.exe to also build TachanShare-Win64.zip.

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
OUT_DIR="${OUT_DIR:-$ROOT_DIR/dist}"
mkdir -p "$OUT_DIR"

echo "==> Building TachanShare.exe (GOOS=windows GOARCH=amd64 CGO_ENABLED=0)..."
(
  cd "$ROOT_DIR/client"
  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w -H=windowsgui" \
    -o "$OUT_DIR/TachanShare.exe" .
)
ls -lh "$OUT_DIR/TachanShare.exe"

if [[ -n "${FFMPEG_BIN:-}" && -f "${FFMPEG_BIN}" ]]; then
  echo "==> Packaging portable ZIP with $FFMPEG_BIN..."
  STAGE="$OUT_DIR/TachanShare"
  rm -rf "$STAGE"
  mkdir -p "$STAGE"
  cp "$OUT_DIR/TachanShare.exe" "$STAGE/TachanShare.exe"
  cp "$FFMPEG_BIN" "$STAGE/ffmpeg.exe"
  cp "$ROOT_DIR/scripts/usage.txt" "$STAGE/使用说明.txt"
  (
    cd "$OUT_DIR"
    rm -f TachanShare-Win64.zip
    zip -6 -r TachanShare-Win64.zip TachanShare
  )
  ls -lh "$OUT_DIR/TachanShare-Win64.zip"
else
  echo "==> Done. Set FFMPEG_BIN=/path/to/ffmpeg.exe to also generate TachanShare-Win64.zip."
fi
