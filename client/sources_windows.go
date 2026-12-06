//go:build windows

package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	srcDpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4
	srcMonitorInfoFPrimary                  = 0x00000001
	srcDwmwaExtendedFrameBounds             = 9
	srcDwmwaCloaked                         = 14
	srcGwlExStyle                           = ^uintptr(19) // -20
	srcWsExToolWindow                       = 0x00000080
	srcWsExAppWindow                        = 0x00040000
	srcProcessQueryLimitedInfo              = 0x00001000
	srcPwRenderFullContent                  = 0x00000002
	srcBiRGB                                = 0
	srcDibRGBColors                         = 0
	srcSrcCopy                              = 0x00CC0020
	srcStretchHalftone                      = 4
	srcThumbMaxW                            = 360
	srcThumbMaxH                            = 202
	srcThumbJPEGQuality                     = 72
	srcMaxWindows                           = 32
	srcMinWindowW                           = 80
	srcMinWindowH                           = 60
	srcMaxCaptureDim                        = 16384
)

var (
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")
	dwmapi = windows.NewLazySystemDLL("dwmapi.dll")

	srcProcSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	srcProcSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	srcProcEnumDisplayMonitors           = user32.NewProc("EnumDisplayMonitors")
	srcProcGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	srcProcEnumWindows                   = user32.NewProc("EnumWindows")
	srcProcIsWindow                      = user32.NewProc("IsWindow")
	srcProcIsWindowVisible               = user32.NewProc("IsWindowVisible")
	srcProcIsIconic                      = user32.NewProc("IsIconic")
	srcProcGetWindowRect                 = user32.NewProc("GetWindowRect")
	srcProcGetWindowTextLengthW          = user32.NewProc("GetWindowTextLengthW")
	srcProcGetWindowTextW                = user32.NewProc("GetWindowTextW")
	srcProcGetClassNameW                 = user32.NewProc("GetClassNameW")
	srcProcGetWindowLongPtrW             = user32.NewProc("GetWindowLongPtrW")
	srcProcGetWindowLongW                = user32.NewProc("GetWindowLongW")
	srcProcGetWindowThreadProcessId      = user32.NewProc("GetWindowThreadProcessId")
	srcProcGetDC                         = user32.NewProc("GetDC")
	srcProcReleaseDC                     = user32.NewProc("ReleaseDC")
	srcProcPrintWindow                   = user32.NewProc("PrintWindow")

	srcProcCreateCompatibleDC     = gdi32.NewProc("CreateCompatibleDC")
	srcProcDeleteDC               = gdi32.NewProc("DeleteDC")
	srcProcCreateCompatibleBitmap = gdi32.NewProc("CreateCompatibleBitmap")
	srcProcCreateDIBSection       = gdi32.NewProc("CreateDIBSection")
	srcProcSelectObject           = gdi32.NewProc("SelectObject")
	srcProcDeleteObject           = gdi32.NewProc("DeleteObject")
	srcProcSetStretchBltMode      = gdi32.NewProc("SetStretchBltMode")
	srcProcSetBrushOrgEx          = gdi32.NewProc("SetBrushOrgEx")
	srcProcStretchBlt             = gdi32.NewProc("StretchBlt")
	srcProcGdiFlush               = gdi32.NewProc("GdiFlush")

	srcProcDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")

	srcProcOpenProcess                = kernel32.NewProc("OpenProcess")
	srcProcQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
	srcProcCloseHandle                = kernel32.NewProc("CloseHandle")
)

type srcRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type srcMonitorInfoExW struct {
	cbSize    uint32
	rcMonitor srcRect
	rcWork    srcRect
	dwFlags   uint32
	szDevice  [32]uint16
}

type srcBitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

type srcRGBQuad struct {
	rgbBlue     byte
	rgbGreen    byte
	rgbRed      byte
	rgbReserved byte
}

type srcBitmapInfo struct {
	bmiHeader srcBitmapInfoHeader
	bmiColors [1]srcRGBQuad
}

type MonitorSource struct {
	ID       int    `json:"id"`
	HMonitor string `json:"hmonitor"`
	Name     string `json:"name"`
	Device   string `json:"device"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	X        int    `json:"x"`
	Y        int    `json:"y"`
	Primary  bool   `json:"primary"`
	Thumb    string `json:"thumb"`
}

type WindowSource struct {
	HWND      string `json:"hwnd"`
	Title     string `json:"title"`
	Exe       string `json:"exe"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Minimized bool   `json:"minimized"`
	Thumb     string `json:"thumb"`
}

type SourcesResponse struct {
	OK       bool            `json:"ok"`
	Monitors []MonitorSource `json:"monitors"`
	Windows  []WindowSource  `json:"windows"`
}

var (
	srcEnumCallbacksOnce sync.Once
	srcMonEnumCB         uintptr
	srcWinEnumCB         uintptr

	srcMonEnumMu   sync.Mutex
	srcMonEnumList []uintptr

	srcWinEnumMu   sync.Mutex
	srcWinEnumList []uintptr

	srcExcludedShellClasses = map[string]struct{}{
		"Progman":                {},
		"WorkerW":                {},
		"Shell_TrayWnd":          {},
		"Shell_SecondaryTrayWnd": {},
	}
)

func srcInitCallbacks() {
	srcEnumCallbacksOnce.Do(func() {
		srcMonEnumCB = syscall.NewCallback(srcMonitorEnumProc)
		srcWinEnumCB = syscall.NewCallback(srcWindowEnumProc)
	})
}

func srcMonitorEnumProc(hMonitor, hdcMonitor, lprcMonitor, dwData uintptr) uintptr {
	srcMonEnumList = append(srcMonEnumList, hMonitor)
	return 1
}

func srcWindowEnumProc(hwnd, lParam uintptr) uintptr {
	srcWinEnumList = append(srcWinEnumList, hwnd)
	return 1
}

// enableDPIAwareness switches the process to Per-Monitor V2 DPI awareness
// (falling back to system DPI awareness on older Windows builds) so that all
// monitor/window coordinates and captures use true physical pixels.
func enableDPIAwareness() {
	if srcProcSetProcessDpiAwarenessContext.Find() == nil {
		r, _, _ := srcProcSetProcessDpiAwarenessContext.Call(srcDpiAwarenessContextPerMonitorAwareV2)
		if uint32(r) != 0 {
			return
		}
	}
	if srcProcSetProcessDPIAware.Find() == nil {
		_, _, _ = srcProcSetProcessDPIAware.Call()
	}
}

func listCaptureSources() SourcesResponse {
	return SourcesResponse{
		OK:       true,
		Monitors: enumerateMonitors(true),
		Windows:  enumerateWindows(true),
	}
}

func getTargetNativeSize(targetType string, monitorIdx int, hmonitor uint64, hwnd uint64) (int, int, string) {
	switch strings.ToLower(strings.TrimSpace(targetType)) {
	case "window":
		if hwnd == 0 {
			return 0, 0, ""
		}
		h := uintptr(hwnd)
		if r, _, _ := srcProcIsWindow.Call(h); uint32(r) == 0 {
			return 0, 0, ""
		}
		rect, ok := getWindowBounds(h)
		if !ok {
			return 0, 0, ""
		}
		w := int(rect.Right - rect.Left)
		hgt := int(rect.Bottom - rect.Top)
		if w <= 0 || hgt <= 0 {
			return 0, 0, ""
		}
		label := getWindowTitle(h)
		if label == "" {
			var pid uint32
			_, _, _ = srcProcGetWindowThreadProcessId.Call(h, uintptr(unsafe.Pointer(&pid)))
			label = getProcessExeName(pid)
		}
		if label == "" {
			label = fmt.Sprintf("窗口 %d", hwnd)
		}
		return w, hgt, label

	case "", "monitor", "screen", "desktop":
		monitors := enumerateMonitors(false)
		if len(monitors) == 0 {
			return 0, 0, ""
		}
		if hmonitor != 0 {
			want := strconv.FormatUint(hmonitor, 10)
			for _, m := range monitors {
				if m.HMonitor == want {
					return m.Width, m.Height, m.Name
				}
			}
		}
		if monitorIdx >= 0 && monitorIdx < len(monitors) {
			m := monitors[monitorIdx]
			return m.Width, m.Height, m.Name
		}
		return 0, 0, ""

	default:
		return 0, 0, ""
	}
}

func enumerateMonitors(withThumbs bool) []MonitorSource {
	srcInitCallbacks()

	srcMonEnumMu.Lock()
	srcMonEnumList = srcMonEnumList[:0]
	_, _, _ = srcProcEnumDisplayMonitors.Call(0, 0, srcMonEnumCB, 0)
	handles := make([]uintptr, len(srcMonEnumList))
	copy(handles, srcMonEnumList)
	srcMonEnumList = nil
	srcMonEnumMu.Unlock()

	monitors := make([]MonitorSource, 0, len(handles))
	for _, hMon := range handles {
		var mi srcMonitorInfoExW
		mi.cbSize = uint32(unsafe.Sizeof(mi))
		r, _, _ := srcProcGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi)))
		if uint32(r) == 0 {
			continue
		}
		w := int(mi.rcMonitor.Right - mi.rcMonitor.Left)
		h := int(mi.rcMonitor.Bottom - mi.rcMonitor.Top)
		if w <= 0 || h <= 0 {
			continue
		}
		monitors = append(monitors, MonitorSource{
			HMonitor: strconv.FormatUint(uint64(hMon), 10),
			Device:   windows.UTF16ToString(mi.szDevice[:]),
			Width:    w,
			Height:   h,
			X:        int(mi.rcMonitor.Left),
			Y:        int(mi.rcMonitor.Top),
			Primary:  (mi.dwFlags & srcMonitorInfoFPrimary) != 0,
		})
	}

	sort.SliceStable(monitors, func(i, j int) bool {
		if monitors[i].Primary != monitors[j].Primary {
			return monitors[i].Primary
		}
		if monitors[i].X != monitors[j].X {
			return monitors[i].X < monitors[j].X
		}
		if monitors[i].Y != monitors[j].Y {
			return monitors[i].Y < monitors[j].Y
		}
		return monitors[i].Device < monitors[j].Device
	})

	for i := range monitors {
		monitors[i].ID = i
		if monitors[i].Primary {
			monitors[i].Name = fmt.Sprintf("主屏幕 (%d×%d)", monitors[i].Width, monitors[i].Height)
		} else {
			monitors[i].Name = fmt.Sprintf("屏幕 %d (%d×%d)", i+1, monitors[i].Width, monitors[i].Height)
		}
		if withThumbs {
			monitors[i].Thumb = captureMonitorThumb(monitors[i].X, monitors[i].Y, monitors[i].Width, monitors[i].Height)
		}
	}

	return monitors
}

func enumerateWindows(withThumbs bool) []WindowSource {
	srcInitCallbacks()

	srcWinEnumMu.Lock()
	srcWinEnumList = srcWinEnumList[:0]
	_, _, _ = srcProcEnumWindows.Call(srcWinEnumCB, 0)
	hwnds := make([]uintptr, len(srcWinEnumList))
	copy(hwnds, srcWinEnumList)
	srcWinEnumList = nil
	srcWinEnumMu.Unlock()

	ownPID := uint32(os.Getpid())
	results := make([]WindowSource, 0, srcMaxWindows)

	for _, hwnd := range hwnds {
		if len(results) >= srcMaxWindows {
			break
		}

		if r, _, _ := srcProcIsWindowVisible.Call(hwnd); uint32(r) == 0 {
			continue
		}
		if r, _, _ := srcProcIsIconic.Call(hwnd); uint32(r) != 0 {
			continue
		}
		if isWindowCloaked(hwnd) {
			continue
		}

		exStyle := getWindowExStyle(hwnd)
		if (exStyle&srcWsExToolWindow) != 0 && (exStyle&srcWsExAppWindow) == 0 {
			continue
		}

		var pid uint32
		_, _, _ = srcProcGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == 0 || pid == ownPID {
			continue
		}

		className := getWindowClassName(hwnd)
		if _, excluded := srcExcludedShellClasses[className]; excluded {
			continue
		}

		title := getWindowTitle(hwnd)
		if title == "" {
			continue
		}

		var winRect srcRect
		if r, _, _ := srcProcGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&winRect))); uint32(r) == 0 {
			continue
		}
		extRect, hasExt := getDwmExtendedFrameBounds(hwnd)
		displayRect := winRect
		if hasExt && extRect.Right > extRect.Left && extRect.Bottom > extRect.Top {
			displayRect = extRect
		}

		w := int(displayRect.Right - displayRect.Left)
		h := int(displayRect.Bottom - displayRect.Top)
		if w < srcMinWindowW || h < srcMinWindowH {
			continue
		}

		exe := getProcessExeName(pid)
		thumb := ""
		if withThumbs {
			thumb = captureWindowThumb(hwnd, winRect, displayRect)
		}

		results = append(results, WindowSource{
			HWND:      strconv.FormatUint(uint64(hwnd), 10),
			Title:     title,
			Exe:       exe,
			Width:     w,
			Height:    h,
			Minimized: false,
			Thumb:     thumb,
		})
	}

	return results
}

func isWindowCloaked(hwnd uintptr) bool {
	if srcProcDwmGetWindowAttribute.Find() != nil {
		return false
	}
	var cloaked uint32
	hr, _, _ := srcProcDwmGetWindowAttribute.Call(
		hwnd,
		srcDwmwaCloaked,
		uintptr(unsafe.Pointer(&cloaked)),
		unsafe.Sizeof(cloaked),
	)
	return int32(hr) == 0 && cloaked != 0
}

func getDwmExtendedFrameBounds(hwnd uintptr) (srcRect, bool) {
	var rect srcRect
	if srcProcDwmGetWindowAttribute.Find() != nil {
		return rect, false
	}
	hr, _, _ := srcProcDwmGetWindowAttribute.Call(
		hwnd,
		srcDwmwaExtendedFrameBounds,
		uintptr(unsafe.Pointer(&rect)),
		unsafe.Sizeof(rect),
	)
	if int32(hr) != 0 {
		return rect, false
	}
	if rect.Right <= rect.Left || rect.Bottom <= rect.Top {
		return rect, false
	}
	return rect, true
}

func getWindowBounds(hwnd uintptr) (srcRect, bool) {
	if rect, ok := getDwmExtendedFrameBounds(hwnd); ok {
		if rect.Left > -30000 || rect.Top > -30000 {
			return rect, true
		}
	}
	if r, _, _ := srcProcIsIconic.Call(hwnd); uint32(r) != 0 {
		return srcRect{}, false
	}
	var rect srcRect
	if r, _, _ := srcProcGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect))); uint32(r) == 0 {
		return srcRect{}, false
	}
	if rect.Right <= rect.Left || rect.Bottom <= rect.Top {
		return srcRect{}, false
	}
	return rect, true
}

func getWindowExStyle(hwnd uintptr) uintptr {
	if srcProcGetWindowLongPtrW.Find() == nil {
		r, _, _ := srcProcGetWindowLongPtrW.Call(hwnd, srcGwlExStyle)
		return r
	}
	r, _, _ := srcProcGetWindowLongW.Call(hwnd, srcGwlExStyle)
	return r
}

func getWindowTitle(hwnd uintptr) string {
	n, _, _ := srcProcGetWindowTextLengthW.Call(hwnd)
	length := int(int32(n))
	if length <= 0 {
		return ""
	}
	buf := make([]uint16, length+1)
	copied, _, _ := srcProcGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if int32(copied) <= 0 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(buf))
}

func getWindowClassName(hwnd uintptr) string {
	var buf [256]uint16
	r, _, _ := srcProcGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	n := int(int32(r))
	if n <= 0 {
		return ""
	}
	if n > len(buf) {
		n = len(buf)
	}
	return windows.UTF16ToString(buf[:n])
}

func getProcessExeName(pid uint32) string {
	if pid == 0 {
		return ""
	}
	hProc, _, _ := srcProcOpenProcess.Call(srcProcessQueryLimitedInfo, 0, uintptr(pid))
	if hProc == 0 {
		return ""
	}
	defer srcProcCloseHandle.Call(hProc)

	var buf [1024]uint16
	size := uint32(len(buf))
	r, _, _ := srcProcQueryFullProcessImageNameW.Call(
		hProc,
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if uint32(r) == 0 || size == 0 {
		return ""
	}
	if int(size) > len(buf) {
		size = uint32(len(buf))
	}
	fullPath := windows.UTF16ToString(buf[:size])
	if fullPath == "" {
		return ""
	}
	return filepath.Base(fullPath)
}

func calcThumbSize(srcW, srcH, maxW, maxH int) (int, int) {
	if srcW <= 0 || srcH <= 0 || maxW <= 0 || maxH <= 0 {
		return 0, 0
	}
	if srcW <= maxW && srcH <= maxH {
		return srcW, srcH
	}
	var dstW, dstH int
	if srcW*maxH >= maxW*srcH {
		dstW = maxW
		dstH = (srcH * maxW) / srcW
	} else {
		dstH = maxH
		dstW = (srcW * maxH) / srcH
	}
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}
	return dstW, dstH
}

func encodeBGRAAsJPEGDataURL(bgra []byte, w, h int) string {
	total := w * h * 4
	if w <= 0 || h <= 0 || len(bgra) < total {
		return ""
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	for i := 0; i < total; i += 4 {
		pix[i+0] = bgra[i+2] // R
		pix[i+1] = bgra[i+1] // G
		pix[i+2] = bgra[i+0] // B
		pix[i+3] = 255       // A
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: srcThumbJPEGQuality}); err != nil {
		return ""
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func captureMonitorThumb(x, y, w, h int) string {
	dstW, dstH := calcThumbSize(w, h, srcThumbMaxW, srcThumbMaxH)
	if dstW <= 0 || dstH <= 0 {
		return ""
	}

	screenDC, _, _ := srcProcGetDC.Call(0)
	if screenDC == 0 {
		return ""
	}
	defer srcProcReleaseDC.Call(0, screenDC)

	memDC, _, _ := srcProcCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return ""
	}
	defer srcProcDeleteDC.Call(memDC)

	var bi srcBitmapInfo
	bi.bmiHeader.biSize = uint32(unsafe.Sizeof(bi.bmiHeader))
	bi.bmiHeader.biWidth = int32(dstW)
	bi.bmiHeader.biHeight = -int32(dstH) // top-down DIB
	bi.bmiHeader.biPlanes = 1
	bi.bmiHeader.biBitCount = 32
	bi.bmiHeader.biCompression = srcBiRGB

	var bitsPtr unsafe.Pointer
	hDib, _, _ := srcProcCreateDIBSection.Call(
		memDC,
		uintptr(unsafe.Pointer(&bi)),
		srcDibRGBColors,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0,
		0,
	)
	if hDib == 0 || bitsPtr == nil {
		if hDib != 0 {
			_, _, _ = srcProcDeleteObject.Call(hDib)
		}
		return ""
	}
	defer srcProcDeleteObject.Call(hDib)

	oldObj, _, _ := srcProcSelectObject.Call(memDC, hDib)
	if oldObj == 0 || oldObj == ^uintptr(0) {
		return ""
	}
	defer srcProcSelectObject.Call(memDC, oldObj)

	_, _, _ = srcProcSetStretchBltMode.Call(memDC, srcStretchHalftone)
	_, _, _ = srcProcSetBrushOrgEx.Call(memDC, 0, 0, 0)

	ok, _, _ := srcProcStretchBlt.Call(
		memDC,
		0,
		0,
		uintptr(dstW),
		uintptr(dstH),
		screenDC,
		uintptr(x),
		uintptr(y),
		uintptr(w),
		uintptr(h),
		srcSrcCopy,
	)
	if uint32(ok) == 0 {
		return ""
	}
	_, _, _ = srcProcGdiFlush.Call()

	bgra := unsafe.Slice((*byte)(bitsPtr), dstW*dstH*4)
	return encodeBGRAAsJPEGDataURL(bgra, dstW, dstH)
}

func captureWindowThumb(hwnd uintptr, winRect, displayRect srcRect) string {
	winW := int(winRect.Right - winRect.Left)
	winH := int(winRect.Bottom - winRect.Top)
	if winW <= 0 || winH <= 0 || winW > srcMaxCaptureDim || winH > srcMaxCaptureDim {
		return ""
	}

	cropX, cropY, cropW, cropH := 0, 0, winW, winH
	if displayRect.Right > displayRect.Left && displayRect.Bottom > displayRect.Top {
		cx := int(displayRect.Left - winRect.Left)
		cy := int(displayRect.Top - winRect.Top)
		cw := int(displayRect.Right - displayRect.Left)
		ch := int(displayRect.Bottom - displayRect.Top)
		if cx < 0 {
			cw += cx
			cx = 0
		}
		if cy < 0 {
			ch += cy
			cy = 0
		}
		if cx+cw > winW {
			cw = winW - cx
		}
		if cy+ch > winH {
			ch = winH - cy
		}
		if cw >= srcMinWindowW && ch >= srcMinWindowH {
			cropX, cropY, cropW, cropH = cx, cy, cw, ch
		}
	}

	dstW, dstH := calcThumbSize(cropW, cropH, srcThumbMaxW, srcThumbMaxH)
	if dstW <= 0 || dstH <= 0 {
		return ""
	}

	screenDC, _, _ := srcProcGetDC.Call(0)
	if screenDC == 0 {
		return ""
	}
	defer srcProcReleaseDC.Call(0, screenDC)

	fullDC, _, _ := srcProcCreateCompatibleDC.Call(screenDC)
	if fullDC == 0 {
		return ""
	}
	defer srcProcDeleteDC.Call(fullDC)

	fullBmp, _, _ := srcProcCreateCompatibleBitmap.Call(screenDC, uintptr(winW), uintptr(winH))
	if fullBmp == 0 {
		return ""
	}
	defer srcProcDeleteObject.Call(fullBmp)

	oldFull, _, _ := srcProcSelectObject.Call(fullDC, fullBmp)
	if oldFull == 0 || oldFull == ^uintptr(0) {
		return ""
	}
	defer srcProcSelectObject.Call(fullDC, oldFull)

	printed, _, _ := srcProcPrintWindow.Call(hwnd, fullDC, srcPwRenderFullContent)
	if uint32(printed) == 0 {
		printed, _, _ = srcProcPrintWindow.Call(hwnd, fullDC, 0)
		if uint32(printed) == 0 {
			return ""
		}
	}

	thumbDC, _, _ := srcProcCreateCompatibleDC.Call(screenDC)
	if thumbDC == 0 {
		return ""
	}
	defer srcProcDeleteDC.Call(thumbDC)

	var bi srcBitmapInfo
	bi.bmiHeader.biSize = uint32(unsafe.Sizeof(bi.bmiHeader))
	bi.bmiHeader.biWidth = int32(dstW)
	bi.bmiHeader.biHeight = -int32(dstH) // top-down DIB
	bi.bmiHeader.biPlanes = 1
	bi.bmiHeader.biBitCount = 32
	bi.bmiHeader.biCompression = srcBiRGB

	var bitsPtr unsafe.Pointer
	hDib, _, _ := srcProcCreateDIBSection.Call(
		thumbDC,
		uintptr(unsafe.Pointer(&bi)),
		srcDibRGBColors,
		uintptr(unsafe.Pointer(&bitsPtr)),
		0,
		0,
	)
	if hDib == 0 || bitsPtr == nil {
		if hDib != 0 {
			_, _, _ = srcProcDeleteObject.Call(hDib)
		}
		return ""
	}
	defer srcProcDeleteObject.Call(hDib)

	oldThumb, _, _ := srcProcSelectObject.Call(thumbDC, hDib)
	if oldThumb == 0 || oldThumb == ^uintptr(0) {
		return ""
	}
	defer srcProcSelectObject.Call(thumbDC, oldThumb)

	_, _, _ = srcProcSetStretchBltMode.Call(thumbDC, srcStretchHalftone)
	_, _, _ = srcProcSetBrushOrgEx.Call(thumbDC, 0, 0, 0)

	ok, _, _ := srcProcStretchBlt.Call(
		thumbDC,
		0,
		0,
		uintptr(dstW),
		uintptr(dstH),
		fullDC,
		uintptr(cropX),
		uintptr(cropY),
		uintptr(cropW),
		uintptr(cropH),
		srcSrcCopy,
	)
	if uint32(ok) == 0 {
		return ""
	}
	_, _, _ = srcProcGdiFlush.Call()

	bgra := unsafe.Slice((*byte)(bitsPtr), dstW*dstH*4)
	return encodeBGRAAsJPEGDataURL(bgra, dstW, dstH)
}
