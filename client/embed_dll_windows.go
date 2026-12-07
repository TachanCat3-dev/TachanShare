//go:build windows && embed_native_dll

package main

import _ "embed"

//go:embed tachan_capture.dll
var embeddedCaptureDLL []byte
