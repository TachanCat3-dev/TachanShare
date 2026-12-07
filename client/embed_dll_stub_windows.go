//go:build windows && !embed_native_dll

package main

// embeddedCaptureDLL is empty when built without `-tags embed_native_dll`
// (e.g. Linux/macOS cross-compiles without a prebuilt tachan_capture.dll).
// TachanShare will still load a side-by-side tachan_capture.dll if present,
// or fall back to ffmpeg.exe automatically.
var embeddedCaptureDLL []byte
