//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	wmAppTray     = 0x8000 + 1
	wmDestroy     = 0x0002
	wmCommand     = 0x0111
	wmRButtonUp   = 0x0205
	wmLButtonDbl  = 0x0203
	nimAdd        = 0x00000000
	nimModify     = 0x00000001
	nimDelete     = 0x00000002
	nifMessage    = 0x00000001
	nifIcon       = 0x00000002
	nifTip        = 0x00000004
	idiApplication = 32512
	mfString      = 0x00000000
	tpmBottomAlign = 0x0020
	tpmLeftAlign   = 0x0000
	tpmReturnCmd   = 0x0100
	cmdOpenUI     = 1001
	cmdExitApp    = 1002
)

var (
	user32               = windows.NewLazySystemDLL("user32.dll")
	shell32              = windows.NewLazySystemDLL("shell32.dll")
	kernel32             = windows.NewLazySystemDLL("kernel32.dll")
	winmm                = windows.NewLazySystemDLL("winmm.dll")
	procRegisterClassExW = user32.NewProc("RegisterClassExW")
	procCreateWindowExW  = user32.NewProc("CreateWindowExW")
	procDefWindowProcW   = user32.NewProc("DefWindowProcW")
	procDestroyWindow    = user32.NewProc("DestroyWindow")
	procPostQuitMessage  = user32.NewProc("PostQuitMessage")
	procGetMessageW      = user32.NewProc("GetMessageW")
	procTranslateMessage = user32.NewProc("TranslateMessage")
	procDispatchMessageW = user32.NewProc("DispatchMessageW")
	procPostMessageW     = user32.NewProc("PostMessageW")
	procLoadIconW        = user32.NewProc("LoadIconW")
	procCreatePopupMenu  = user32.NewProc("CreatePopupMenu")
	procAppendMenuW      = user32.NewProc("AppendMenuW")
	procTrackPopupMenu   = user32.NewProc("TrackPopupMenu")
	procDestroyMenu      = user32.NewProc("DestroyMenu")
	procSetForegroundWin = user32.NewProc("SetForegroundWindow")
	procGetCursorPos     = user32.NewProc("GetCursorPos")
	procShellNotifyIconW = shell32.NewProc("Shell_NotifyIconW")
	procGetModuleHandleW  = kernel32.NewProc("GetModuleHandleW")
	procGetCurrentProcess = kernel32.NewProc("GetCurrentProcess")
	procSetPriorityClass  = kernel32.NewProc("SetPriorityClass")
	procTimeBeginPeriod   = winmm.NewProc("timeBeginPeriod")
	procTimeEndPeriod     = winmm.NewProc("timeEndPeriod")
)

const (
	normalPriorityClass = 0x00000020
	highPriorityClass   = 0x00000080
)

func boostProcessPriority() func() {
	if procGetCurrentProcess.Find() != nil || procSetPriorityClass.Find() != nil {
		return func() {}
	}
	h, _, _ := procGetCurrentProcess.Call()
	if h == 0 {
		return func() {}
	}
	r, _, _ := procSetPriorityClass.Call(h, highPriorityClass)
	if r == 0 {
		return func() {}
	}
	return func() {
		_, _, _ = procSetPriorityClass.Call(h, normalPriorityClass)
	}
}

func enableHighResTimer() func() {
	if procTimeBeginPeriod.Find() != nil || procTimeEndPeriod.Find() != nil {
		return func() {}
	}
	r, _, _ := procTimeBeginPeriod.Call(1)
	if r != 0 {
		return func() {}
	}
	return func() {
		_, _, _ = procTimeEndPeriod.Call(1)
	}
}

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x, y int32
}

type msg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconDataW struct {
	cbSize           uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         windows.GUID
	hBalloonIcon     uintptr
}

func configureHiddenCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

func configureHighPriorityHiddenCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000 | highPriorityClass, // CREATE_NO_WINDOW | HIGH_PRIORITY_CLASS
	}
}

func registerProtocol() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Classes\tachanshare`, registry.SET_VALUE)
	if err != nil {
		return exe, err
	}
	defer k.Close()
	if err := k.SetStringValue("", "URL:TachanShare Protocol"); err != nil {
		return exe, err
	}
	if err := k.SetStringValue("URL Protocol", ""); err != nil {
		return exe, err
	}

	ik, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Classes\tachanshare\DefaultIcon`, registry.SET_VALUE)
	if err == nil {
		_ = ik.SetStringValue("", fmt.Sprintf(`"%s",0`, exe))
		ik.Close()
	}

	ck, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Classes\tachanshare\shell\open\command`, registry.SET_VALUE)
	if err != nil {
		return exe, err
	}
	defer ck.Close()
	if err := ck.SetStringValue("", fmt.Sprintf(`"%s" "%%1"`, exe)); err != nil {
		return exe, err
	}
	return exe, nil
}

func unregisterProtocol() error {
	for _, sub := range []string{
		`Software\Classes\tachanshare\shell\open\command`,
		`Software\Classes\tachanshare\shell\open`,
		`Software\Classes\tachanshare\shell`,
		`Software\Classes\tachanshare\DefaultIcon`,
		`Software\Classes\tachanshare`,
	} {
		_ = registry.DeleteKey(registry.CURRENT_USER, sub)
	}
	return nil
}

func isProtocolRegistered() (bool, string) {
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Classes\tachanshare\shell\open\command`, registry.QUERY_VALUE)
	if err != nil {
		return false, ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue("")
	if err != nil {
		return false, ""
	}
	return true, v
}

type trayIcon struct {
	hwnd   uintptr
	onOpen func()
	onExit func()
}

var activeTray *trayIcon

func setTip(dst *[128]uint16, s string) {
	u, err := windows.UTF16FromString(s)
	if err != nil {
		return
	}
	for i := 0; i < len(dst); i++ {
		dst[i] = 0
	}
	n := len(u)
	if n > len(dst)-1 {
		n = len(dst) - 1
	}
	copy(dst[:n], u[:n])
}

func trayWndProc(hwnd uintptr, umsg uint32, wParam, lParam uintptr) uintptr {
	switch umsg {
	case wmAppTray:
		switch uint32(lParam) {
		case wmLButtonDbl:
			if activeTray != nil && activeTray.onOpen != nil {
				go activeTray.onOpen()
			}
			return 0
		case wmRButtonUp:
			var pt point
			procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			hMenu, _, _ := procCreatePopupMenu.Call()
			if hMenu != 0 {
				tOpen, _ := windows.UTF16PtrFromString("打开控制面板")
				tExit, _ := windows.UTF16PtrFromString("停止共享并退出")
				procAppendMenuW.Call(hMenu, mfString, cmdOpenUI, uintptr(unsafe.Pointer(tOpen)))
				procAppendMenuW.Call(hMenu, mfString, cmdExitApp, uintptr(unsafe.Pointer(tExit)))
				procSetForegroundWin.Call(hwnd)
				cmd, _, _ := procTrackPopupMenu.Call(hMenu, tpmBottomAlign|tpmLeftAlign|tpmReturnCmd, uintptr(pt.x), uintptr(pt.y), 0, hwnd, 0)
				procDestroyMenu.Call(hMenu)
				if cmd == cmdOpenUI && activeTray != nil && activeTray.onOpen != nil {
					go activeTray.onOpen()
				} else if cmd == cmdExitApp && activeTray != nil && activeTray.onExit != nil {
					go activeTray.onExit()
				}
			}
			return 0
		}
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(umsg), wParam, lParam)
	return ret
}

func startTray(tooltip string, onOpen, onExit func()) *trayIcon {
	t := &trayIcon{onOpen: onOpen, onExit: onExit}
	activeTray = t
	ready := make(chan struct{})

	go func() {
		hInst, _, _ := procGetModuleHandleW.Call(0)
		clsName, _ := windows.UTF16PtrFromString("TachanShareTrayClass")
		wc := wndClassExW{
			cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
			lpfnWndProc:   syscall.NewCallback(trayWndProc),
			hInstance:     hInst,
			lpszClassName: clsName,
		}
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		hwnd, _, _ := procCreateWindowExW.Call(
			0, uintptr(unsafe.Pointer(clsName)), uintptr(unsafe.Pointer(clsName)),
			0, 0, 0, 0, 0, 0, 0, hInst, 0,
		)
		t.hwnd = hwnd
		if hwnd != 0 {
			hIcon, _, _ := procLoadIconW.Call(0, idiApplication)
			var nid notifyIconDataW
			nid.cbSize = uint32(unsafe.Sizeof(nid))
			nid.hWnd = hwnd
			nid.uID = 1
			nid.uFlags = nifMessage | nifIcon | nifTip
			nid.uCallbackMessage = wmAppTray
			nid.hIcon = hIcon
			setTip(&nid.szTip, tooltip)
			procShellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(&nid)))
		}
		close(ready)

		var m msg
		for {
			r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
			if int32(r) <= 0 {
				break
			}
			procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
			procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		}
	}()

	<-ready
	return t
}

func (t *trayIcon) updateTooltip(tooltip string) {
	if t == nil || t.hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = t.hwnd
	nid.uID = 1
	nid.uFlags = nifTip
	setTip(&nid.szTip, tooltip)
	procShellNotifyIconW.Call(nimModify, uintptr(unsafe.Pointer(&nid)))
}

func (t *trayIcon) remove() {
	if t == nil || t.hwnd == 0 {
		return
	}
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = t.hwnd
	nid.uID = 1
	procShellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(&nid)))
	procPostMessageW.Call(t.hwnd, wmDestroy, 0, 0)
}
