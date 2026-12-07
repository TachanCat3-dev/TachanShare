#!/usr/bin/env bash
set -euo pipefail

# Cross-compile TachanShare.exe (Windows 64-bit, pure Go / zero CGO)
# Works on Linux, macOS, or Windows (Git Bash) with Go 1.24+.
#
# Modes:
#   1. Zero-FFmpeg single-file mode (recommended):
#      Build client/tachan_capture.dll first via `client\native\build.cmd` on Windows.
#      This script auto-detects client/tachan_capture.dll, embeds it into TachanShare.exe
#      via `-tags embed_native_dll`, and packages dist/TachanShare-Win64.zip (~8.5 MB).
#   2. Fallback mode (Linux/macOS without Windows SDK):
#      Builds TachanShare.exe without embedded DLL (still loads side-by-side tachan_capture.dll
#      or falls back to ffmpeg.exe). Optionally pass FFMPEG_BIN=/path/to/ffmpeg.exe to bundle FFmpeg.

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
OUT_DIR="${OUT_DIR:-$ROOT_DIR/dist}"
mkdir -p "$OUT_DIR"

BUILD_TAGS=()
EMBEDDED_DLL=0
if [[ -f "$ROOT_DIR/client/tachan_capture.dll" ]]; then
  echo "==> Found client/tachan_capture.dll — enabling single-file zero-FFmpeg embed (-tags embed_native_dll)"
  BUILD_TAGS=(-tags embed_native_dll)
  EMBEDDED_DLL=1
else
  echo "==> client/tachan_capture.dll not found — building fallback binary (loads side-by-side DLL or ffmpeg.exe)"
fi

echo "==> Building TachanShare.exe (GOOS=windows GOARCH=amd64 CGO_ENABLED=0)..."
(
  cd "$ROOT_DIR/client"
  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
    go build "${BUILD_TAGS[@]}" -trimpath -ldflags="-s -w -H=windowsgui" \
    -o "$OUT_DIR/TachanShare.exe" .
)
ls -lh "$OUT_DIR/TachanShare.exe"

package_zip() {
  PYTHONUTF8=1 python3 - "$OUT_DIR" "$ROOT_DIR/scripts/usage.txt" "${FFMPEG_BIN:-}" << 'PY'
import os, sys, zipfile

out_dir, usage_src, ffmpeg_bin = sys.argv[1], sys.argv[2], sys.argv[3]
exe_src = os.path.join(out_dir, "TachanShare.exe")
zpath = os.path.join(out_dir, "TachanShare-Win64.zip")
if os.path.exists(zpath):
    os.remove(zpath)

usage_txt = open(usage_src, encoding="utf-8").read().replace("\r\n", "\n").replace("\n", "\r\n")
usage_bytes = b"\xef\xbb\xbf" + usage_txt.encode("utf-8")

with zipfile.ZipFile(zpath, "w", compression=zipfile.ZIP_DEFLATED, compresslevel=6) as zf:
    zf.write(exe_src, "TachanShare/TachanShare.exe")
    zf.writestr("TachanShare/使用说明.txt", usage_bytes)
    if ffmpeg_bin and os.path.isfile(ffmpeg_bin):
        zf.write(ffmpeg_bin, "TachanShare/ffmpeg.exe")

print(f"Packaged {zpath} ({os.path.getsize(zpath)/1024/1024:.2f} MB)")
PY
  ls -lh "$OUT_DIR/TachanShare-Win64.zip"
}

if [[ "$EMBEDDED_DLL" -eq 1 ]] || [[ -n "${FFMPEG_BIN:-}" && -f "${FFMPEG_BIN}" ]]; then
  echo "==> Packaging portable ZIP..."
  package_zip
else
  echo "==> Done. Build client/native/build.cmd on Windows (or pass FFMPEG_BIN=...) to also generate TachanShare-Win64.zip."
fi
