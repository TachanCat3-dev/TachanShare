//go:build windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"
	"golang.org/x/sys/windows"
)

const (
	coinitMultithreaded = 0x0
	clsctxAll           = 0x17

	eRender           = 0
	eConsole          = 0
	deviceStateActive = 0x00000001

	audclntShareModeShared     = 0
	audclntStreamFlagsLoopback = 0x00020000
	audclntBufferFlagsSilent   = 0x2

	vtBlob                                = 65
	audclntActivationTypeProcessLoopback  = 1
	processLoopbackModeIncludeTargetTree  = 0
	processLoopbackModeExcludeTargetTree  = 1
	hrENoInterface                        = 0x80004002

	hrSOK                     uint32 = 0x00000000
	hrSFalse                  uint32 = 0x00000001
	hrRPCChangedMode          uint32 = 0x80010106
	hrAudclntSBufferEmpty     uint32 = 0x08890001
	hrAudclntEDeviceInvalidat uint32 = 0x88890004

	waveFormatPCM        uint16 = 0x0001
	waveFormatIEEEFloat  uint16 = 0x0003
	waveFormatExtensible uint16 = 0xFFFE

	wasapiBufferDuration100ns = 1_000_000 // 100ms in 100ns units
)

var (
	ole32                         = windows.NewLazySystemDLL("ole32.dll")
	mmdevapi                      = windows.NewLazySystemDLL("mmdevapi.dll")
	audioUser32                   = windows.NewLazySystemDLL("user32.dll")
	procCoInitializeEx            = ole32.NewProc("CoInitializeEx")
	procCoUninitialize            = ole32.NewProc("CoUninitialize")
	procCoCreateInstance          = ole32.NewProc("CoCreateInstance")
	procCoTaskMemFree             = ole32.NewProc("CoTaskMemFree")
	procActivateAudioInterface    = mmdevapi.NewProc("ActivateAudioInterfaceAsync")
	procGetWindowThreadProcessIdA = audioUser32.NewProc("GetWindowThreadProcessId")

	// {00000000-0000-0000-C000-000000000046}
	iidIUnknown = windows.GUID{
		Data1: 0x00000000,
		Data2: 0x0000,
		Data3: 0x0000,
		Data4: [8]byte{0xC0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46},
	}
	// {94EA2B94-E9CC-49E0-C0FF-EE64CA8F5B90}
	iidIAgileObject = windows.GUID{
		Data1: 0x94EA2B94,
		Data2: 0xE9CC,
		Data3: 0x49E0,
		Data4: [8]byte{0xC0, 0xFF, 0xEE, 0x64, 0xCA, 0x8F, 0x5B, 0x90},
	}
	// {41D949AB-9862-444A-80F6-C261334DA5EB}
	iidIActivateAudioInterfaceCompletionHandler = windows.GUID{
		Data1: 0x41D949AB,
		Data2: 0x9862,
		Data3: 0x444A,
		Data4: [8]byte{0x80, 0xF6, 0xC2, 0x61, 0x33, 0x4D, 0xA5, 0xEB},
	}

	// {BCDE0395-E52F-467C-8E3D-C4579291692E}
	clsidMMDeviceEnumerator = windows.GUID{
		Data1: 0xBCDE0395,
		Data2: 0xE52F,
		Data3: 0x467C,
		Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E},
	}
	// {A95664D2-9614-4F35-A746-DE8DB63617E6}
	iidIMMDeviceEnumerator = windows.GUID{
		Data1: 0xA95664D2,
		Data2: 0x9614,
		Data3: 0x4F35,
		Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6},
	}
	// {77AA99A0-1BD6-484F-8BC7-2C654C9A9B6F}
	iidIAudioSessionManager2 = windows.GUID{
		Data1: 0x77AA99A0,
		Data2: 0x1BD6,
		Data3: 0x484F,
		Data4: [8]byte{0x8B, 0xC7, 0x2C, 0x65, 0x4C, 0x9A, 0x9B, 0x6F},
	}
	// {BFB7FF88-7239-4FC9-8FA2-07C950BE9C6D}
	iidIAudioSessionControl2 = windows.GUID{
		Data1: 0xBFB7FF88,
		Data2: 0x7239,
		Data3: 0x4FC9,
		Data4: [8]byte{0x8F, 0xA2, 0x07, 0xC9, 0x50, 0xBE, 0x9C, 0x6D},
	}
	// {1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}
	iidIAudioClient = windows.GUID{
		Data1: 0x1CB9AD4C,
		Data2: 0xDBFA,
		Data3: 0x4C32,
		Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2},
	}
	// {C8ADBD64-E71E-48A0-A4DE-185C395CD317}
	iidIAudioCaptureClient = windows.GUID{
		Data1: 0xC8ADBD64,
		Data2: 0xE71E,
		Data3: 0x48A0,
		Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17},
	}
	// {00000001-0000-0010-8000-00AA00389B71}
	ksSubtypePCM = windows.GUID{
		Data1: 0x00000001,
		Data2: 0x0000,
		Data3: 0x0010,
		Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71},
	}
	// {00000003-0000-0010-8000-00AA00389B71}
	ksSubtypeIEEEFloat = windows.GUID{
		Data1: 0x00000003,
		Data2: 0x0000,
		Data3: 0x0010,
		Data4: [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71},
	}
)

type comIUnknownVtbl struct {
	queryInterface uintptr
	addRef         uintptr
	release        uintptr
}

type immDeviceEnumeratorVtbl struct {
	comIUnknownVtbl
	enumAudioEndpoints                     uintptr
	getDefaultAudioEndpoint                uintptr
	getDevice                              uintptr
	registerEndpointNotificationCallback   uintptr
	unregisterEndpointNotificationCallback uintptr
}

type immDeviceEnumerator struct {
	vtbl *immDeviceEnumeratorVtbl
}

func (e *immDeviceEnumerator) Release() {
	if e != nil && e.vtbl != nil {
		_, _, _ = syscall.SyscallN(e.vtbl.release, uintptr(unsafe.Pointer(e)))
	}
}

func (e *immDeviceEnumerator) GetDefaultAudioEndpoint(dataFlow, role uint32) (*immDevice, error) {
	var dev *immDevice
	hr, _, _ := syscall.SyscallN(
		e.vtbl.getDefaultAudioEndpoint,
		uintptr(unsafe.Pointer(e)),
		uintptr(dataFlow),
		uintptr(role),
		uintptr(unsafe.Pointer(&dev)),
	)
	if hrFailed(hr) {
		return nil, fmt.Errorf("IMMDeviceEnumerator::GetDefaultAudioEndpoint failed: 0x%08X", uint32(hr))
	}
	return dev, nil
}

func (e *immDeviceEnumerator) EnumAudioEndpoints(dataFlow, stateMask uint32) (*immDeviceCollection, error) {
	var col *immDeviceCollection
	hr, _, _ := syscall.SyscallN(
		e.vtbl.enumAudioEndpoints,
		uintptr(unsafe.Pointer(e)),
		uintptr(dataFlow),
		uintptr(stateMask),
		uintptr(unsafe.Pointer(&col)),
	)
	if hrFailed(hr) || col == nil {
		return nil, fmt.Errorf("IMMDeviceEnumerator::EnumAudioEndpoints failed: 0x%08X", uint32(hr))
	}
	return col, nil
}

type immDeviceCollectionVtbl struct {
	comIUnknownVtbl
	getCount uintptr
	item     uintptr
}

type immDeviceCollection struct {
	vtbl *immDeviceCollectionVtbl
}

func (c *immDeviceCollection) Release() {
	if c != nil && c.vtbl != nil {
		_, _, _ = syscall.SyscallN(c.vtbl.release, uintptr(unsafe.Pointer(c)))
	}
}

func (c *immDeviceCollection) GetCount() (uint32, error) {
	var n uint32
	hr, _, _ := syscall.SyscallN(c.vtbl.getCount, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&n)))
	if hrFailed(hr) {
		return 0, fmt.Errorf("IMMDeviceCollection::GetCount failed: 0x%08X", uint32(hr))
	}
	return n, nil
}

func (c *immDeviceCollection) Item(idx uint32) (*immDevice, error) {
	var dev *immDevice
	hr, _, _ := syscall.SyscallN(c.vtbl.item, uintptr(unsafe.Pointer(c)), uintptr(idx), uintptr(unsafe.Pointer(&dev)))
	if hrFailed(hr) || dev == nil {
		return nil, fmt.Errorf("IMMDeviceCollection::Item failed: 0x%08X", uint32(hr))
	}
	return dev, nil
}

type immDeviceVtbl struct {
	comIUnknownVtbl
	activate          uintptr
	openPropertyStore uintptr
	getID             uintptr
	getState          uintptr
}

type immDevice struct {
	vtbl *immDeviceVtbl
}

func (d *immDevice) Release() {
	if d != nil && d.vtbl != nil {
		_, _, _ = syscall.SyscallN(d.vtbl.release, uintptr(unsafe.Pointer(d)))
	}
}

func (d *immDevice) ActivateAudioClient() (*iAudioClient, error) {
	var client *iAudioClient
	hr, _, _ := syscall.SyscallN(
		d.vtbl.activate,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		uintptr(clsctxAll),
		0,
		uintptr(unsafe.Pointer(&client)),
	)
	if hrFailed(hr) {
		return nil, fmt.Errorf("IMMDevice::Activate(IAudioClient) failed: 0x%08X", uint32(hr))
	}
	return client, nil
}

func (d *immDevice) ActivateAudioSessionManager2() (*iAudioSessionManager2, error) {
	var mgr *iAudioSessionManager2
	hr, _, _ := syscall.SyscallN(
		d.vtbl.activate,
		uintptr(unsafe.Pointer(d)),
		uintptr(unsafe.Pointer(&iidIAudioSessionManager2)),
		uintptr(clsctxAll),
		0,
		uintptr(unsafe.Pointer(&mgr)),
	)
	if hrFailed(hr) || mgr == nil {
		return nil, fmt.Errorf("IMMDevice::Activate(IAudioSessionManager2) failed: 0x%08X", uint32(hr))
	}
	return mgr, nil
}

type iAudioSessionManager2Vtbl struct {
	comIUnknownVtbl
	getAudioSessionControl            uintptr
	getSimpleAudioVolume              uintptr
	getSessionEnumerator              uintptr
	registerSessionNotification       uintptr
	unregisterSessionNotification     uintptr
	registerDuckNotification          uintptr
	unregisterDuckNotification        uintptr
}

type iAudioSessionManager2 struct {
	vtbl *iAudioSessionManager2Vtbl
}

func (m *iAudioSessionManager2) Release() {
	if m != nil && m.vtbl != nil {
		_, _, _ = syscall.SyscallN(m.vtbl.release, uintptr(unsafe.Pointer(m)))
	}
}

func (m *iAudioSessionManager2) GetSessionEnumerator() (*iAudioSessionEnumerator, error) {
	var se *iAudioSessionEnumerator
	hr, _, _ := syscall.SyscallN(m.vtbl.getSessionEnumerator, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(&se)))
	if hrFailed(hr) || se == nil {
		return nil, fmt.Errorf("IAudioSessionManager2::GetSessionEnumerator failed: 0x%08X", uint32(hr))
	}
	return se, nil
}

type iAudioSessionEnumeratorVtbl struct {
	comIUnknownVtbl
	getCount   uintptr
	getSession uintptr
}

type iAudioSessionEnumerator struct {
	vtbl *iAudioSessionEnumeratorVtbl
}

func (e *iAudioSessionEnumerator) Release() {
	if e != nil && e.vtbl != nil {
		_, _, _ = syscall.SyscallN(e.vtbl.release, uintptr(unsafe.Pointer(e)))
	}
}

func (e *iAudioSessionEnumerator) GetCount() (int32, error) {
	var n int32
	hr, _, _ := syscall.SyscallN(e.vtbl.getCount, uintptr(unsafe.Pointer(e)), uintptr(unsafe.Pointer(&n)))
	if hrFailed(hr) {
		return 0, fmt.Errorf("IAudioSessionEnumerator::GetCount failed: 0x%08X", uint32(hr))
	}
	return n, nil
}

func (e *iAudioSessionEnumerator) GetSession(idx int32) (*iAudioSessionControl, error) {
	var ctrl *iAudioSessionControl
	hr, _, _ := syscall.SyscallN(e.vtbl.getSession, uintptr(unsafe.Pointer(e)), uintptr(idx), uintptr(unsafe.Pointer(&ctrl)))
	if hrFailed(hr) || ctrl == nil {
		return nil, fmt.Errorf("IAudioSessionEnumerator::GetSession failed: 0x%08X", uint32(hr))
	}
	return ctrl, nil
}

type iAudioSessionControlVtbl struct {
	comIUnknownVtbl
	getState uintptr
}

type iAudioSessionControl struct {
	vtbl *iAudioSessionControlVtbl
}

func (c *iAudioSessionControl) Release() {
	if c != nil && c.vtbl != nil {
		_, _, _ = syscall.SyscallN(c.vtbl.release, uintptr(unsafe.Pointer(c)))
	}
}

func (c *iAudioSessionControl) QueryControl2() (*iAudioSessionControl2, error) {
	var ctrl2 *iAudioSessionControl2
	hr, _, _ := syscall.SyscallN(
		c.vtbl.queryInterface,
		uintptr(unsafe.Pointer(c)),
		uintptr(unsafe.Pointer(&iidIAudioSessionControl2)),
		uintptr(unsafe.Pointer(&ctrl2)),
	)
	if hrFailed(hr) || ctrl2 == nil {
		return nil, fmt.Errorf("QueryInterface(IAudioSessionControl2) failed: 0x%08X", uint32(hr))
	}
	return ctrl2, nil
}

type iAudioSessionControl2Vtbl struct {
	comIUnknownVtbl
	getState                         uintptr
	getDisplayName                   uintptr
	setDisplayName                   uintptr
	getIconPath                      uintptr
	setIconPath                      uintptr
	getGroupingParam                 uintptr
	setGroupingParam                 uintptr
	registerAudioSessionNotification uintptr
	unregisterAudioSessionNotif      uintptr
	getSessionIdentifier             uintptr
	getSessionInstanceIdentifier     uintptr
	getProcessId                     uintptr
	isSystemSoundsSession            uintptr
	setDuckingPreference             uintptr
}

type iAudioSessionControl2 struct {
	vtbl *iAudioSessionControl2Vtbl
}

func (c *iAudioSessionControl2) Release() {
	if c != nil && c.vtbl != nil {
		_, _, _ = syscall.SyscallN(c.vtbl.release, uintptr(unsafe.Pointer(c)))
	}
}

func (c *iAudioSessionControl2) GetProcessId() (uint32, error) {
	var pid uint32
	hr, _, _ := syscall.SyscallN(c.vtbl.getProcessId, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(&pid)))
	if hrFailed(hr) {
		return 0, fmt.Errorf("GetProcessId failed: 0x%08X", uint32(hr))
	}
	return pid, nil
}

func (c *iAudioSessionControl2) IsSystemSoundsSession() bool {
	hr, _, _ := syscall.SyscallN(c.vtbl.isSystemSoundsSession, uintptr(unsafe.Pointer(c)))
	return uint32(hr) == hrSOK
}

type iAudioClientVtbl struct {
	comIUnknownVtbl
	initialize        uintptr
	getBufferSize     uintptr
	getStreamLatency  uintptr
	getCurrentPadding uintptr
	isFormatSupported uintptr
	getMixFormat      uintptr
	getDevicePeriod   uintptr
	start             uintptr
	stop              uintptr
	reset             uintptr
	setEventHandle    uintptr
	getService        uintptr
}

type iAudioClient struct {
	vtbl *iAudioClientVtbl
}

func (c *iAudioClient) Release() {
	if c != nil && c.vtbl != nil {
		_, _, _ = syscall.SyscallN(c.vtbl.release, uintptr(unsafe.Pointer(c)))
	}
}

func (c *iAudioClient) GetMixFormat() (*byte, error) {
	var fmtPtr *byte
	hr, _, _ := syscall.SyscallN(
		c.vtbl.getMixFormat,
		uintptr(unsafe.Pointer(c)),
		uintptr(unsafe.Pointer(&fmtPtr)),
	)
	if hrFailed(hr) {
		return nil, fmt.Errorf("IAudioClient::GetMixFormat failed: 0x%08X", uint32(hr))
	}
	if fmtPtr == nil {
		return nil, fmt.Errorf("IAudioClient::GetMixFormat returned nil format")
	}
	return fmtPtr, nil
}

func (c *iAudioClient) Initialize(shareMode, streamFlags uint32, bufferDuration, periodicity int64, fmtPtr *byte) error {
	hr, _, _ := syscall.SyscallN(
		c.vtbl.initialize,
		uintptr(unsafe.Pointer(c)),
		uintptr(shareMode),
		uintptr(streamFlags),
		uintptr(bufferDuration),
		uintptr(periodicity),
		uintptr(unsafe.Pointer(fmtPtr)),
		0,
	)
	if hrFailed(hr) {
		return fmt.Errorf("IAudioClient::Initialize(loopback) failed: 0x%08X", uint32(hr))
	}
	return nil
}

func (c *iAudioClient) GetCaptureClient() (*iAudioCaptureClient, error) {
	var capClient *iAudioCaptureClient
	hr, _, _ := syscall.SyscallN(
		c.vtbl.getService,
		uintptr(unsafe.Pointer(c)),
		uintptr(unsafe.Pointer(&iidIAudioCaptureClient)),
		uintptr(unsafe.Pointer(&capClient)),
	)
	if hrFailed(hr) {
		return nil, fmt.Errorf("IAudioClient::GetService(IAudioCaptureClient) failed: 0x%08X", uint32(hr))
	}
	return capClient, nil
}

func (c *iAudioClient) Start() error {
	hr, _, _ := syscall.SyscallN(c.vtbl.start, uintptr(unsafe.Pointer(c)))
	if hrFailed(hr) {
		return fmt.Errorf("IAudioClient::Start failed: 0x%08X", uint32(hr))
	}
	return nil
}

func (c *iAudioClient) Stop() {
	if c != nil && c.vtbl != nil {
		_, _, _ = syscall.SyscallN(c.vtbl.stop, uintptr(unsafe.Pointer(c)))
	}
}

type iAudioCaptureClientVtbl struct {
	comIUnknownVtbl
	getBuffer         uintptr
	releaseBuffer     uintptr
	getNextPacketSize uintptr
}

type iAudioCaptureClient struct {
	vtbl *iAudioCaptureClientVtbl
}

func (c *iAudioCaptureClient) Release() {
	if c != nil && c.vtbl != nil {
		_, _, _ = syscall.SyscallN(c.vtbl.release, uintptr(unsafe.Pointer(c)))
	}
}

func (c *iAudioCaptureClient) GetNextPacketSize() (uint32, uint32) {
	var frames uint32
	hr, _, _ := syscall.SyscallN(
		c.vtbl.getNextPacketSize,
		uintptr(unsafe.Pointer(c)),
		uintptr(unsafe.Pointer(&frames)),
	)
	return frames, uint32(hr)
}

func (c *iAudioCaptureClient) GetBuffer() (*byte, uint32, uint32, uint32) {
	var data *byte
	var frames uint32
	var flags uint32
	hr, _, _ := syscall.SyscallN(
		c.vtbl.getBuffer,
		uintptr(unsafe.Pointer(c)),
		uintptr(unsafe.Pointer(&data)),
		uintptr(unsafe.Pointer(&frames)),
		uintptr(unsafe.Pointer(&flags)),
		0,
		0,
	)
	return data, frames, flags, uint32(hr)
}

func (c *iAudioCaptureClient) ReleaseBuffer(frames uint32) uint32 {
	hr, _, _ := syscall.SyscallN(
		c.vtbl.releaseBuffer,
		uintptr(unsafe.Pointer(c)),
		uintptr(frames),
	)
	return uint32(hr)
}

func hrFailed(hr uintptr) bool {
	return int32(hr) < 0
}

func hr32Failed(hr uint32) bool {
	return int32(hr) < 0
}

type wasapiAudioFormat struct {
	ffmpegFmt      string
	sampleRate     int
	channels       int
	bytesPerSample int
	frameBytes     int
}

// parseWaveFormat decodes packed WAVEFORMATEX / WAVEFORMATEXTENSIBLE from CoTaskMem.
func parseWaveFormat(fmtPtr *byte) (wasapiAudioFormat, error) {
	base := unsafe.Slice(fmtPtr, 18)
	formatTag := binary.LittleEndian.Uint16(base[0:2])
	channels := int(binary.LittleEndian.Uint16(base[2:4]))
	sampleRate := int(binary.LittleEndian.Uint32(base[4:8]))
	blockAlign := int(binary.LittleEndian.Uint16(base[12:14]))
	bitsPerSample := int(binary.LittleEndian.Uint16(base[14:16]))
	cbSize := binary.LittleEndian.Uint16(base[16:18])

	if channels <= 0 || sampleRate <= 0 || bitsPerSample <= 0 || bitsPerSample%8 != 0 {
		return wasapiAudioFormat{}, fmt.Errorf("invalid WASAPI mix format: tag=0x%04X ch=%d sr=%d bits=%d", formatTag, channels, sampleRate, bitsPerSample)
	}
	bytesPerSample := bitsPerSample / 8
	if blockAlign <= 0 {
		blockAlign = channels * bytesPerSample
	}

	var ffmpegFmt string
	switch formatTag {
	case waveFormatIEEEFloat:
		if bitsPerSample != 32 {
			return wasapiAudioFormat{}, fmt.Errorf("unsupported IEEE float bit depth: %d", bitsPerSample)
		}
		ffmpegFmt = "f32le"
	case waveFormatPCM:
		switch bitsPerSample {
		case 16:
			ffmpegFmt = "s16le"
		case 24:
			ffmpegFmt = "s24le"
		case 32:
			ffmpegFmt = "s32le"
		default:
			return wasapiAudioFormat{}, fmt.Errorf("unsupported PCM bit depth: %d", bitsPerSample)
		}
	case waveFormatExtensible:
		if cbSize < 22 {
			return wasapiAudioFormat{}, fmt.Errorf("WAVEFORMATEXTENSIBLE cbSize too small: %d", cbSize)
		}
		ext := unsafe.Slice(fmtPtr, 40)
		subFormat := windows.GUID{
			Data1: binary.LittleEndian.Uint32(ext[24:28]),
			Data2: binary.LittleEndian.Uint16(ext[28:30]),
			Data3: binary.LittleEndian.Uint16(ext[30:32]),
		}
		copy(subFormat.Data4[:], ext[32:40])

		switch subFormat {
		case ksSubtypeIEEEFloat:
			if bitsPerSample != 32 {
				return wasapiAudioFormat{}, fmt.Errorf("unsupported extensible IEEE float bit depth: %d", bitsPerSample)
			}
			ffmpegFmt = "f32le"
		case ksSubtypePCM:
			switch bitsPerSample {
			case 16:
				ffmpegFmt = "s16le"
			case 24:
				ffmpegFmt = "s24le"
			case 32:
				ffmpegFmt = "s32le"
			default:
				return wasapiAudioFormat{}, fmt.Errorf("unsupported extensible PCM bit depth: %d", bitsPerSample)
			}
		default:
			return wasapiAudioFormat{}, fmt.Errorf("unsupported WAVEFORMATEXTENSIBLE SubFormat: %v", subFormat)
		}
	default:
		return wasapiAudioFormat{}, fmt.Errorf("unsupported WAVEFORMATEX wFormatTag: 0x%04X", formatTag)
	}

	return wasapiAudioFormat{
		ffmpegFmt:      ffmpegFmt,
		sampleRate:     sampleRate,
		channels:       channels,
		bytesPerSample: bytesPerSample,
		frameBytes:     blockAlign,
	}, nil
}

type wasapiInitResult struct {
	format wasapiAudioFormat
	mode   string
	err    error
}

type audioCaptureTarget struct {
	targetPID uint32
	exclude   bool
	label     string
}

type audioClientProcessLoopbackParams struct {
	TargetProcessId     uint32
	ProcessLoopbackMode uint32
}

type audioClientActivationParams struct {
	ActivationType       uint32
	ProcessLoopbackParam audioClientProcessLoopbackParams
}

type propVariantBlob struct {
	vt        uint16
	r1        uint16
	r2        uint16
	r3        uint16
	cbSize    uint32
	_pad      uint32
	pBlobData uintptr
}

type waveFormatEx struct {
	wFormatTag      uint16
	nChannels       uint16
	nSamplesPerSec  uint32
	nAvgBytesPerSec uint32
	nBlockAlign     uint16
	wBitsPerSample  uint16
	cbSize          uint16
}

type iActivateAudioInterfaceAsyncOperationVtbl struct {
	comIUnknownVtbl
	getActivateResult uintptr
}

type iActivateAudioInterfaceAsyncOperation struct {
	vtbl *iActivateAudioInterfaceAsyncOperationVtbl
}

func (o *iActivateAudioInterfaceAsyncOperation) Release() {
	if o != nil && o.vtbl != nil {
		_, _, _ = syscall.SyscallN(o.vtbl.release, uintptr(unsafe.Pointer(o)))
	}
}

func (o *iActivateAudioInterfaceAsyncOperation) GetActivateResult() (uint32, *iAudioClient, error) {
	var actHR uint32
	var unk *iAudioClient
	hr, _, _ := syscall.SyscallN(
		o.vtbl.getActivateResult,
		uintptr(unsafe.Pointer(o)),
		uintptr(unsafe.Pointer(&actHR)),
		uintptr(unsafe.Pointer(&unk)),
	)
	if hrFailed(hr) {
		return actHR, nil, fmt.Errorf("GetActivateResult failed: 0x%08X", uint32(hr))
	}
	return actHR, unk, nil
}

type iActivateAudioInterfaceCompletionHandlerVtbl struct {
	comIUnknownVtbl
	activateCompleted uintptr
}

type processLoopbackHandler struct {
	vtbl     *iActivateAudioInterfaceCompletionHandlerVtbl
	refCount int32
	ev       windows.Handle
}

var (
	plHandlerVtblOnce sync.Once
	plHandlerVtbl     iActivateAudioInterfaceCompletionHandlerVtbl
)

func initProcessLoopbackVtbl() {
	plHandlerVtblOnce.Do(func() {
		plHandlerVtbl = iActivateAudioInterfaceCompletionHandlerVtbl{
			comIUnknownVtbl: comIUnknownVtbl{
				queryInterface: syscall.NewCallback(func(this, riid, ppv uintptr) uintptr {
					if ppv == 0 || riid == 0 {
						return uintptr(0x80004003) // E_POINTER
					}
					g := *(*windows.GUID)(unsafe.Pointer(riid))
					if g == iidIUnknown || g == iidIAgileObject || g == iidIActivateAudioInterfaceCompletionHandler {
						*(*uintptr)(unsafe.Pointer(ppv)) = this
						h := (*processLoopbackHandler)(unsafe.Pointer(this))
						atomic.AddInt32(&h.refCount, 1)
						return uintptr(hrSOK)
					}
					*(*uintptr)(unsafe.Pointer(ppv)) = 0
					return uintptr(hrENoInterface)
				}),
				addRef: syscall.NewCallback(func(this uintptr) uintptr {
					h := (*processLoopbackHandler)(unsafe.Pointer(this))
					return uintptr(atomic.AddInt32(&h.refCount, 1))
				}),
				release: syscall.NewCallback(func(this uintptr) uintptr {
					h := (*processLoopbackHandler)(unsafe.Pointer(this))
					return uintptr(atomic.AddInt32(&h.refCount, -1))
				}),
			},
			activateCompleted: syscall.NewCallback(func(this, _ uintptr) uintptr {
				h := (*processLoopbackHandler)(unsafe.Pointer(this))
				if h.ev != 0 {
					_ = windows.SetEvent(h.ev)
				}
				return uintptr(hrSOK)
			}),
		}
	})
}

// voiceExcludedExes lists desktop voice/IM/conferencing apps whose audio is excluded
// during full-screen sharing so friends never hear echo from TS6, QQ, WeChat, Discord,
// KOOK, OOPZ, YY, Tencent Meeting, etc. Exact executable names are matched so non-voice
// siblings like qqmusic.exe / qqplayer.exe / qqbrowser.exe remain captured.
var voiceExcludedExes = map[string]bool{
	// TeamSpeak
	"teamspeak.exe":       true,
	"ts3client_win64.exe": true,
	"ts3client_win32.exe": true,
	"ts5client_win64.exe": true,
	"ts6.exe":             true,
	"ts6client.exe":       true,
	// QQ / TIM
	"qq.exe":         true,
	"qqkit.exe":      true,
	"qqcall.exe":     true,
	"qqprotect.exe":  true,
	"tim.exe":        true,
	"txplatform.exe": true,
	// WeChat / WeCom
	"wechat.exe":      true,
	"weixin.exe":      true,
	"wechatappex.exe": true,
	"wxwork.exe":      true,
	// Discord
	"discord.exe":            true,
	"discordptb.exe":         true,
	"discordcanary.exe":      true,
	"discorddevelopment.exe": true,
	"vesktop.exe":            true,
	"armcord.exe":            true,
	// KOOK / Kaiheila / OOPZ / YY / HeyBox Voice
	"kook.exe":         true,
	"kaiheila.exe":     true,
	"oopz.exe":         true,
	"yy.exe":           true,
	"yyclient.exe":     true,
	"yyexternal.exe":   true,
	"yylauncher.exe":   true,
	"heyboxvoice.exe":  true,
	"heybox_voice.exe": true,
	"xiaoheihevoice.exe": true,
	// Conferencing & IM
	"wemeetapp.exe":    true,
	"wemeet.exe":       true,
	"voovmeeting.exe":  true,
	"telegram.exe":     true,
	"dingtalk.exe":     true,
	"feishu.exe":       true,
	"lark.exe":         true,
	"zoom.exe":         true,
	"teams.exe":        true,
	"ms-teams.exe":     true,
	"skype.exe":        true,
	"slack.exe":        true,
	"mumble.exe":       true,
	"ventrilo.exe":     true,
	"cc.exe":           true,
	"cclauncher.exe":   true,
	"ttvoice.exe":      true,
	"dobestvoice.exe":  true,
	"bilibilivoice.exe": true,
	"fanbook.exe":      true,
	"guilded.exe":      true,
	"element.exe":      true,
	// Self / capture binaries
	"tachanshare.exe": true,
	"ffmpeg.exe":      true,
}

type winProcInfo struct {
	pid  uint32
	ppid uint32
	exe  string // lowercase basename, e.g. "qq.exe"
}

func snapshotProcesses() map[uint32]winProcInfo {
	out := map[uint32]winProcInfo{}
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer windows.CloseHandle(snap)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return out
	}
	for {
		out[pe.ProcessID] = winProcInfo{
			pid:  pe.ProcessID,
			ppid: pe.ParentProcessID,
			exe:  strings.ToLower(windows.UTF16ToString(pe.ExeFile[:])),
		}
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	return out
}

func isVoiceOrSelfExcluded(pid uint32, ownPID uint32, procs map[uint32]winProcInfo) (bool, string) {
	if pid == 0 || pid == ownPID {
		return true, "self"
	}
	cur := pid
	seen := map[uint32]bool{}
	for step := 0; step < 16; step++ {
		if cur == 0 || seen[cur] {
			break
		}
		seen[cur] = true
		info, ok := procs[cur]
		if !ok {
			break
		}
		if voiceExcludedExes[info.exe] {
			return true, info.exe
		}
		cur = info.ppid
	}
	return false, ""
}

// sameExeRootPID walks up only through ancestors sharing the exact same executable name
// (e.g. chrome.exe -> chrome.exe) and never crosses into launchers like explorer.exe or steam.exe.
func sameExeRootPID(pid uint32, procs map[uint32]winProcInfo) uint32 {
	info, ok := procs[pid]
	if !ok || info.exe == "" {
		return pid
	}
	baseExe := info.exe
	cur := pid
	seen := map[uint32]bool{pid: true}
	for step := 0; step < 16; step++ {
		parent, hasParent := procs[procs[cur].ppid]
		if !hasParent || parent.pid == 0 || seen[parent.pid] || parent.exe != baseExe {
			break
		}
		seen[parent.pid] = true
		cur = parent.pid
	}
	return cur
}

func isAncestorPID(ancestor, pid uint32, procs map[uint32]winProcInfo) bool {
	if ancestor == 0 || pid == 0 || ancestor == pid {
		return false
	}
	cur := pid
	seen := map[uint32]bool{pid: true}
	for step := 0; step < 16; step++ {
		info, ok := procs[cur]
		if !ok || info.ppid == 0 || seen[info.ppid] {
			break
		}
		if info.ppid == ancestor {
			return true
		}
		seen[info.ppid] = true
		cur = info.ppid
	}
	return false
}

func listNonVoiceAudioRoots(enumerator *immDeviceEnumerator, ownPID uint32, procs map[uint32]winProcInfo) (map[uint32]string, []string) {
	roots := map[uint32]string{}
	excludedSet := map[string]bool{}

	col, err := enumerator.EnumAudioEndpoints(eRender, deviceStateActive)
	if err != nil {
		return roots, nil
	}
	defer col.Release()

	devCount, err := col.GetCount()
	if err != nil {
		return roots, nil
	}

	for d := uint32(0); d < devCount; d++ {
		dev, err := col.Item(d)
		if err != nil {
			continue
		}
		mgr, err := dev.ActivateAudioSessionManager2()
		dev.Release()
		if err != nil {
			continue
		}
		se, err := mgr.GetSessionEnumerator()
		mgr.Release()
		if err != nil {
			continue
		}
		cnt, err := se.GetCount()
		if err == nil {
			for i := int32(0); i < cnt; i++ {
				ctrl, err := se.GetSession(i)
				if err != nil {
					continue
				}
				ctrl2, err := ctrl.QueryControl2()
				ctrl.Release()
				if err != nil {
					continue
				}
				isSys := ctrl2.IsSystemSoundsSession()
				pid, pidErr := ctrl2.GetProcessId()
				ctrl2.Release()
				if pidErr != nil || isSys || pid == 0 {
					continue
				}
				if excl, reason := isVoiceOrSelfExcluded(pid, ownPID, procs); excl {
					if reason != "" && reason != "self" && reason != "tachanshare.exe" && reason != "ffmpeg.exe" {
						excludedSet[reason] = true
					}
					continue
				}
				root := sameExeRootPID(pid, procs)
				// Double-check root is not excluded
				if excl, _ := isVoiceOrSelfExcluded(root, ownPID, procs); excl {
					continue
				}
				exe := procs[root].exe
				if exe == "" {
					exe = fmt.Sprintf("pid-%d", root)
				}
				roots[root] = exe
			}
		}
		se.Release()
	}

	// Remove any root that is a descendant of another selected root to prevent double-capture.
	for pid := range roots {
		for other := range roots {
			if other != pid && isAncestorPID(other, pid, procs) {
				delete(roots, pid)
				break
			}
		}
	}

	excludedList := make([]string, 0, len(excludedSet))
	for name := range excludedSet {
		excludedList = append(excludedList, name)
	}
	sort.Strings(excludedList)
	return roots, excludedList
}

func resolveWindowAudioTarget(targetHWND uint64) audioCaptureTarget {
	if targetHWND > 0 && procGetWindowThreadProcessIdA.Find() == nil {
		var pid uint32
		_, _, _ = procGetWindowThreadProcessIdA.Call(uintptr(targetHWND), uintptr(unsafe.Pointer(&pid)))
		if pid > 0 {
			procs := snapshotProcesses()
			root := sameExeRootPID(pid, procs)
			exe := procs[root].exe
			if exe == "" {
				exe = fmt.Sprintf("pid=%d", root)
			}
			return audioCaptureTarget{
				targetPID: root,
				exclude:   false,
				label:     fmt.Sprintf("app-include(%s:%d)", exe, root),
			}
		}
	}
	return audioCaptureTarget{label: "desktop-all"}
}

func probeProcessLoopbackSupport() bool {
	if procActivateAudioInterface.Find() != nil {
		return false
	}
	cl, _, err := activateProcessLoopbackAudioClient(audioCaptureTarget{
		targetPID: uint32(os.Getpid()),
		exclude:   false,
		label:     "probe",
	})
	if err != nil || cl == nil {
		return false
	}
	cl.Release()
	return true
}

type procAudioStream struct {
	pid       uint32
	exe       string
	client    *iAudioClient
	cap       *iAudioCaptureClient
	fifo      []float32 // interleaved stereo float32 (2 floats per frame)
	primed    bool
	lastSeen  time.Time
}

func (s *procAudioStream) close() {
	if s.client != nil {
		s.client.Stop()
	}
	if s.cap != nil {
		s.cap.Release()
		s.cap = nil
	}
	if s.client != nil {
		s.client.Release()
		s.client = nil
	}
}

func softClipF32(x float32) float32 {
	if x > 0.95 {
		if x >= 1.5 {
			return 1.0
		}
		return 0.95 + 0.05*float32(math.Tanh(float64((x-0.95)/0.05)))
	}
	if x < -0.95 {
		if x <= -1.5 {
			return -1.0
		}
		return -0.95 + 0.05*float32(math.Tanh(float64((x+0.95)/0.05)))
	}
	return x
}

// runMultiProcessVoiceExcludedMixer captures every non-voice audio session on the PC via
// per-process WASAPI INCLUDE loopback and mixes them cleanly on a wall-clock-locked 48kHz
// stereo float32 timeline. Voice apps (TS6, QQ, WeChat, Discord, KOOK, OOPZ, YY, Tencent
// Meeting, Telegram, etc.) are never attached, guaranteeing zero echo even when multiple
// voice apps run simultaneously.
func runMultiProcessVoiceExcludedMixer(
	ctx context.Context,
	enumerator *immDeviceEnumerator,
	readyCh chan<- wasapiInitResult,
	writerCh <-chan io.Writer,
	onFatal func(),
) {
	mixerFmt := wasapiAudioFormat{
		ffmpegFmt:      "f32le",
		sampleRate:     48000,
		channels:       2,
		bytesPerSample: 4,
		frameBytes:     8,
	}
	ownPID := uint32(os.Getpid())

	streams := map[uint32]*procAudioStream{}
	failedUntil := map[uint32]time.Time{}
	closeAllStreams := func() {
		for pid, st := range streams {
			st.close()
			delete(streams, pid)
		}
	}
	defer closeAllStreams()

	syncStreams := func(initial bool) {
		now := time.Now()
		procs := snapshotProcesses()
		wanted, excludedActive := listNonVoiceAudioRoots(enumerator, ownPID, procs)

		// Attach newly discovered non-voice audio apps.
		for pid, exe := range wanted {
			if st, exists := streams[pid]; exists {
				st.lastSeen = now
				continue
			}
			if until, blocked := failedUntil[pid]; blocked && now.Before(until) {
				continue
			}
			cl, _, err := activateProcessLoopbackAudioClient(audioCaptureTarget{
				targetPID: pid,
				exclude:   false,
				label:     exe,
			})
			if err != nil || cl == nil {
				failedUntil[pid] = now.Add(15 * time.Second)
				log.Printf("[audio] mixer skip pid=%d (%s): %v", pid, exe, err)
				continue
			}
			cp, err := cl.GetCaptureClient()
			if err != nil {
				cl.Release()
				failedUntil[pid] = now.Add(15 * time.Second)
				continue
			}
			if err := cl.Start(); err != nil {
				cp.Release()
				cl.Release()
				failedUntil[pid] = now.Add(15 * time.Second)
				continue
			}
			streams[pid] = &procAudioStream{
				pid:      pid,
				exe:      exe,
				client:   cl,
				cap:      cp,
				fifo:     make([]float32, 0, 4800),
				lastSeen: now,
			}
			if !initial {
				log.Printf("[audio] mixer +attach %s (pid=%d)", exe, pid)
			}
		}

		// Detach exited processes or stale sessions.
		for pid, st := range streams {
			_, alive := procs[pid]
			if !alive || now.Sub(st.lastSeen) > 10*time.Second {
				log.Printf("[audio] mixer -detach %s (pid=%d)", st.exe, pid)
				st.close()
				delete(streams, pid)
			}
		}

		if initial {
			attached := make([]string, 0, len(streams))
			for _, st := range streams {
				attached = append(attached, fmt.Sprintf("%s(%d)", st.exe, st.pid))
			}
			sort.Strings(attached)
			log.Printf("[audio] voice-excluded mixer ready: attached=[%s] excluded_active=[%s]",
				strings.Join(attached, ", "), strings.Join(excludedActive, ", "))
		}
	}

	syncStreams(true)

	readyCh <- wasapiInitResult{format: mixerFmt, mode: "multi-app-voice-excluded"}

	var dst io.Writer
	select {
	case dst = <-writerCh:
		if dst == nil {
			return
		}
	case <-ctx.Done():
		return
	}

	log.Printf("[audio] WASAPI loopback started [multi-app-voice-excluded]: %s %dHz %dch (%d bytes/frame)",
		mixerFmt.ffmpegFmt, mixerFmt.sampleRate, mixerFmt.channels, mixerFmt.frameBytes)

	const (
		sampleRate     = 48000
		channels       = 2
		preRollSamples = 960 * channels  // 20ms prime threshold -> 10ms steady cushion after first 10ms pull
		maxFifoSamples = 2400 * channels // 50ms cap to stay tight & synchronized
		trimToSamples  = 960 * channels  // trim target when capping drift
		maxTickFrames  = sampleRate / 5  // 200ms safety cap
	)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	lastEmit := time.Now()
	lastScan := time.Now()
	var fracFrames float64
	mixFloats := make([]float32, maxTickFrames*channels)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			if now.Sub(lastScan) >= 500*time.Millisecond {
				lastScan = now
				syncStreams(false)
			}

			// 1. Drain newly arrived packets from all attached non-voice streams.
			for pid, st := range streams {
				broken := false
				for {
					pktFrames, hrNext := st.cap.GetNextPacketSize()
					if hr32Failed(hrNext) {
						broken = true
						break
					}
					if pktFrames == 0 {
						break
					}
					dataPtr, numFrames, flags, hrBuf := st.cap.GetBuffer()
					if hr32Failed(hrBuf) {
						broken = true
						break
					}
					if hrBuf == hrAudclntSBufferEmpty || numFrames == 0 {
						_ = st.cap.ReleaseBuffer(numFrames)
						break
					}
					nSamples := int(numFrames) * channels
					isSilent := (flags&audclntBufferFlagsSilent) != 0 || dataPtr == nil
					if isSilent {
						// Append silence only if already primed; avoid per-packet heap allocation.
						if st.primed {
							prev := len(st.fifo)
							need := prev + nSamples
							if cap(st.fifo) < need {
								grown := make([]float32, need, max(need, cap(st.fifo)*2))
								copy(grown, st.fifo)
								st.fifo = grown
							} else {
								st.fifo = st.fifo[:need]
								clear(st.fifo[prev:need])
							}
						}
					} else {
						src := unsafe.Slice((*float32)(unsafe.Pointer(dataPtr)), nSamples)
						st.fifo = append(st.fifo, src...)
					}
					hrRel := st.cap.ReleaseBuffer(numFrames)
					if hr32Failed(hrRel) {
						broken = true
						break
					}
				}
				if broken {
					log.Printf("[audio] mixer stream error, detaching %s (pid=%d)", st.exe, pid)
					st.close()
					delete(streams, pid)
					continue
				}
				if !st.primed && len(st.fifo) >= preRollSamples {
					st.primed = true
				}
				if len(st.fifo) > maxFifoSamples {
					drop := len(st.fifo) - trimToSamples
					copy(st.fifo, st.fifo[drop:])
					st.fifo = st.fifo[:trimToSamples]
				}
			}

			// 2. Emit exact wall-clock-paced mixed stereo float32 frames.
			elapsed := now.Sub(lastEmit)
			if elapsed <= 0 {
				continue
			}
			exactFrames := float64(sampleRate)*elapsed.Seconds() + fracFrames
			framesToEmit := int(exactFrames)
			if framesToEmit <= 0 {
				continue
			}
			if framesToEmit > maxTickFrames {
				framesToEmit = maxTickFrames
				fracFrames = 0
			} else {
				fracFrames = exactFrames - float64(framesToEmit)
			}
			lastEmit = now

			outSamples := framesToEmit * channels
			outSlice := mixFloats[:outSamples]
			clear(outSlice)

			for _, st := range streams {
				if !st.primed || len(st.fifo) == 0 {
					continue
				}
				take := outSamples
				if take > len(st.fifo) {
					take = len(st.fifo)
				}
				for i := 0; i < take; i++ {
					outSlice[i] += st.fifo[i]
				}
				rem := len(st.fifo) - take
				if rem > 0 {
					copy(st.fifo, st.fifo[take:])
					st.fifo = st.fifo[:rem]
				} else {
					st.fifo = st.fifo[:0]
					st.primed = false
				}
			}

			for i := 0; i < outSamples; i++ {
				if outSlice[i] > 0.95 || outSlice[i] < -0.95 {
					outSlice[i] = softClipF32(outSlice[i])
				}
			}

			outBytes := unsafe.Slice((*byte)(unsafe.Pointer(&outSlice[0])), outSamples*4)
			if _, err := dst.Write(outBytes); err != nil {
				if ctx.Err() == nil {
					log.Printf("[audio] FFmpeg stdin mixer write failed: %v", err)
					onFatal()
				}
				return
			}
		}
	}
}

func activateProcessLoopbackAudioClient(target audioCaptureTarget) (*iAudioClient, wasapiAudioFormat, error) {
	if procActivateAudioInterface.Find() != nil {
		return nil, wasapiAudioFormat{}, fmt.Errorf("ActivateAudioInterfaceAsync unavailable")
	}
	initProcessLoopbackVtbl()

	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, wasapiAudioFormat{}, fmt.Errorf("CreateEvent failed: %w", err)
	}
	defer windows.CloseHandle(ev)

	mode := uint32(processLoopbackModeIncludeTargetTree)
	if target.exclude {
		mode = uint32(processLoopbackModeExcludeTargetTree)
	}
	actParams := audioClientActivationParams{
		ActivationType: audclntActivationTypeProcessLoopback,
		ProcessLoopbackParam: audioClientProcessLoopbackParams{
			TargetProcessId:     target.targetPID,
			ProcessLoopbackMode: mode,
		},
	}
	pv := propVariantBlob{
		vt:        vtBlob,
		cbSize:    uint32(unsafe.Sizeof(actParams)),
		pBlobData: uintptr(unsafe.Pointer(&actParams)),
	}
	handler := &processLoopbackHandler{
		vtbl:     &plHandlerVtbl,
		refCount: 1,
		ev:       ev,
	}

	var pinner runtime.Pinner
	pinner.Pin(&actParams)
	pinner.Pin(&pv)
	pinner.Pin(handler)
	pinner.Pin(&plHandlerVtbl)
	defer pinner.Unpin()

	devID, err := windows.UTF16PtrFromString(`VAD\Process_Loopback`)
	if err != nil {
		return nil, wasapiAudioFormat{}, err
	}

	var asyncOp *iActivateAudioInterfaceAsyncOperation
	hr, _, _ := procActivateAudioInterface.Call(
		uintptr(unsafe.Pointer(devID)),
		uintptr(unsafe.Pointer(&iidIAudioClient)),
		uintptr(unsafe.Pointer(&pv)),
		uintptr(unsafe.Pointer(handler)),
		uintptr(unsafe.Pointer(&asyncOp)),
	)
	if hrFailed(hr) {
		return nil, wasapiAudioFormat{}, fmt.Errorf("ActivateAudioInterfaceAsync failed: 0x%08X", uint32(hr))
	}
	if asyncOp != nil {
		defer asyncOp.Release()
	}

	waitRes, err := windows.WaitForSingleObject(ev, 3000)
	if err != nil || waitRes != windows.WAIT_OBJECT_0 {
		return nil, wasapiAudioFormat{}, fmt.Errorf("ActivateAudioInterfaceAsync wait timeout/error (res=%d, err=%v)", waitRes, err)
	}
	if asyncOp == nil {
		return nil, wasapiAudioFormat{}, fmt.Errorf("ActivateAudioInterfaceAsync returned nil operation")
	}

	actHR, client, err := asyncOp.GetActivateResult()
	if err != nil {
		return nil, wasapiAudioFormat{}, err
	}
	if hr32Failed(actHR) || client == nil {
		return nil, wasapiAudioFormat{}, fmt.Errorf("process loopback activateResult failed: 0x%08X", actHR)
	}

	// Process loopback does not support GetMixFormat(); initialize directly with 48kHz stereo float32.
	wfx := waveFormatEx{
		wFormatTag:      waveFormatIEEEFloat,
		nChannels:       2,
		nSamplesPerSec:  48000,
		nAvgBytesPerSec: 48000 * 8,
		nBlockAlign:     8,
		wBitsPerSample:  32,
		cbSize:          0,
	}
	if err := client.Initialize(
		audclntShareModeShared,
		audclntStreamFlagsLoopback,
		wasapiBufferDuration100ns,
		0,
		(*byte)(unsafe.Pointer(&wfx)),
	); err != nil {
		client.Release()
		return nil, wasapiAudioFormat{}, fmt.Errorf("process loopback Initialize failed: %w", err)
	}

	format := wasapiAudioFormat{
		ffmpegFmt:      "f32le",
		sampleRate:     48000,
		channels:       2,
		bytesPerSample: 4,
		frameBytes:     8,
	}
	return client, format, nil
}

// runWASAPILoopback runs on a dedicated OS-locked thread, initializes COM + WASAPI loopback
// (preferring Windows 10/11 process loopback for per-app window capture or TeamSpeak exclusion),
// reports the detected mix format on readyCh, then waits for the PCM writer on writerCh and
// streams audio (plus wall-clock-paced silence when silent) until ctx is done.
func runWASAPILoopback(
	ctx context.Context,
	targetHWND uint64,
	readyCh chan<- wasapiInitResult,
	writerCh <-chan io.Writer,
	onFatal func(),
) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hr, _, _ := procCoInitializeEx.Call(0, uintptr(coinitMultithreaded))
	comInited := false
	switch uint32(hr) {
	case hrSOK, hrSFalse:
		comInited = true
	case hrRPCChangedMode:
		comInited = false
	default:
		if hrFailed(hr) {
			readyCh <- wasapiInitResult{err: fmt.Errorf("CoInitializeEx failed: 0x%08X", uint32(hr))}
			return
		}
		comInited = true
	}
	if comInited {
		defer procCoUninitialize.Call()
	}

	// Full-screen mode: prefer multi-process voice-excluded mixer on Windows 10 2004+ / Win11
	// so ALL voice/IM apps (TS6, QQ, WeChat, Discord, KOOK, OOPZ, YY, Tencent Meeting, etc.)
	// are simultaneously excluded with zero echo.
	if targetHWND == 0 && probeProcessLoopbackSupport() {
		var enumerator *immDeviceEnumerator
		hr, _, _ = procCoCreateInstance.Call(
			uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
			0,
			uintptr(clsctxAll),
			uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
			uintptr(unsafe.Pointer(&enumerator)),
		)
		if !hrFailed(hr) && enumerator != nil {
			defer enumerator.Release()
			runMultiProcessVoiceExcludedMixer(ctx, enumerator, readyCh, writerCh, onFatal)
			return
		}
		log.Printf("[audio] CoCreateInstance(MMDeviceEnumerator) for mixer failed: 0x%08X, falling back", uint32(hr))
	}

	var audioClient *iAudioClient
	var format wasapiAudioFormat
	captureMode := "desktop-all"

	if targetHWND > 0 {
		target := resolveWindowAudioTarget(targetHWND)
		if target.targetPID > 0 {
			plClient, plFmt, plErr := activateProcessLoopbackAudioClient(target)
			if plErr == nil && plClient != nil {
				audioClient = plClient
				format = plFmt
				captureMode = target.label
			} else {
				log.Printf("[audio] process loopback (%s) unavailable, falling back to full desktop loopback: %v", target.label, plErr)
			}
		}
	}

	var defaultEnumerator *immDeviceEnumerator
	openDefaultEndpoint := func() (*iAudioClient, *iAudioCaptureClient, wasapiAudioFormat, error) {
		if defaultEnumerator == nil {
			hr, _, _ = procCoCreateInstance.Call(
				uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)),
				0,
				uintptr(clsctxAll),
				uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)),
				uintptr(unsafe.Pointer(&defaultEnumerator)),
			)
			if hrFailed(hr) || defaultEnumerator == nil {
				return nil, nil, wasapiAudioFormat{}, fmt.Errorf("CoCreateInstance(MMDeviceEnumerator) failed: 0x%08X", uint32(hr))
			}
		}
		device, err := defaultEnumerator.GetDefaultAudioEndpoint(eRender, eConsole)
		if err != nil {
			return nil, nil, wasapiAudioFormat{}, err
		}
		defer device.Release()

		devClient, err := device.ActivateAudioClient()
		if err != nil {
			return nil, nil, wasapiAudioFormat{}, err
		}
		fmtPtr, err := devClient.GetMixFormat()
		if err != nil {
			devClient.Release()
			return nil, nil, wasapiAudioFormat{}, err
		}
		parsedFmt, parseErr := parseWaveFormat(fmtPtr)
		if parseErr != nil {
			procCoTaskMemFree.Call(uintptr(unsafe.Pointer(fmtPtr)))
			devClient.Release()
			return nil, nil, wasapiAudioFormat{}, parseErr
		}
		initErr := devClient.Initialize(
			audclntShareModeShared,
			audclntStreamFlagsLoopback,
			wasapiBufferDuration100ns,
			0,
			fmtPtr,
		)
		procCoTaskMemFree.Call(uintptr(unsafe.Pointer(fmtPtr)))
		if initErr != nil {
			devClient.Release()
			return nil, nil, wasapiAudioFormat{}, initErr
		}
		capClient, err := devClient.GetCaptureClient()
		if err != nil {
			devClient.Release()
			return nil, nil, wasapiAudioFormat{}, err
		}
		return devClient, capClient, parsedFmt, nil
	}
	defer func() {
		if defaultEnumerator != nil {
			defaultEnumerator.Release()
		}
	}()

	var captureClient *iAudioCaptureClient
	if audioClient == nil {
		var err error
		audioClient, captureClient, format, err = openDefaultEndpoint()
		if err != nil {
			readyCh <- wasapiInitResult{err: err}
			return
		}
	} else {
		var err error
		captureClient, err = audioClient.GetCaptureClient()
		if err != nil {
			audioClient.Release()
			readyCh <- wasapiInitResult{err: err}
			return
		}
	}
	defer func() {
		if captureClient != nil {
			captureClient.Release()
		}
		if audioClient != nil {
			audioClient.Stop()
			audioClient.Release()
		}
	}()

	readyCh <- wasapiInitResult{format: format, mode: captureMode}

	var dst io.Writer
	select {
	case dst = <-writerCh:
		if dst == nil {
			return
		}
	case <-ctx.Done():
		return
	}

	if err := audioClient.Start(); err != nil {
		log.Printf("[audio] %v", err)
		onFatal()
		return
	}

	log.Printf("[audio] WASAPI loopback started [%s]: %s %dHz %dch (%d bytes/frame)",
		captureMode, format.ffmpegFmt, format.sampleRate, format.channels, format.frameBytes)

	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	zeroBuf := make([]byte, format.sampleRate/5*format.frameBytes) // 200ms zero buffer
	pcmBuf := make([]byte, 0, format.sampleRate/10*format.frameBytes)

	writeZeros := func(totalBytes int) error {
		for totalBytes > 0 {
			n := totalBytes
			if n > len(zeroBuf) {
				n = len(zeroBuf)
			}
			if _, err := dst.Write(zeroBuf[:n]); err != nil {
				return err
			}
			totalBytes -= n
		}
		return nil
	}

	lastAudioTime := time.Now()
	var lastSilenceTime time.Time
	var silenceFracFrames float64
	maxSilenceFrames := format.sampleRate / 5 // cap at 200ms per tick in case of OS sleep

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			gotFrames := false
			for {
				packetFrames, hrNext := captureClient.GetNextPacketSize()
				if hr32Failed(hrNext) {
					if hrNext == hrAudclntEDeviceInvalidat && captureMode == "desktop-all" {
						log.Printf("[audio] default render device invalidated (0x%08X), attempting seamless hot-swap...", hrNext)
						captureClient.Release()
						captureClient = nil
						audioClient.Stop()
						audioClient.Release()
						audioClient = nil
						reopened := false
						for attempt := 0; attempt < 6; attempt++ {
							select {
							case <-ctx.Done():
								return
							case <-time.After(500 * time.Millisecond):
							}
							nc, ncap, nfmt, rerr := openDefaultEndpoint()
							if rerr == nil && nfmt == format {
								if serr := nc.Start(); serr == nil {
									audioClient = nc
									captureClient = ncap
									reopened = true
									log.Printf("[audio] hot-swapped to new default render device seamlessly")
									break
								}
								ncap.Release()
								nc.Release()
							} else if rerr == nil {
								ncap.Release()
								nc.Release()
								log.Printf("[audio] new default render device format changed (%dHz/%dch/%s -> %dHz/%dch/%s), stopping",
									format.sampleRate, format.channels, format.ffmpegFmt, nfmt.sampleRate, nfmt.channels, nfmt.ffmpegFmt)
								break
							}
						}
						if reopened {
							break
						}
					} else {
						log.Printf("[audio] GetNextPacketSize failed: 0x%08X", hrNext)
					}
					onFatal()
					return
				}
				if packetFrames == 0 {
					break
				}

				dataPtr, numFrames, flags, hrBuf := captureClient.GetBuffer()
				if hr32Failed(hrBuf) {
					log.Printf("[audio] GetBuffer failed: 0x%08X", hrBuf)
					onFatal()
					return
				}
				if hrBuf == hrAudclntSBufferEmpty || numFrames == 0 {
					_ = captureClient.ReleaseBuffer(numFrames)
					break
				}

				byteLen := int(numFrames) * format.frameBytes
				isSilent := (flags&audclntBufferFlagsSilent) != 0 || dataPtr == nil
				if !isSilent {
					if cap(pcmBuf) < byteLen {
						pcmBuf = make([]byte, byteLen)
					} else {
						pcmBuf = pcmBuf[:byteLen]
					}
					copy(pcmBuf, unsafe.Slice(dataPtr, byteLen))
				}

				hrRel := captureClient.ReleaseBuffer(numFrames)
				if hr32Failed(hrRel) {
					log.Printf("[audio] ReleaseBuffer failed: 0x%08X", hrRel)
					onFatal()
					return
				}

				var wErr error
				if isSilent {
					wErr = writeZeros(byteLen)
				} else {
					_, wErr = dst.Write(pcmBuf)
				}
				if wErr != nil {
					if ctx.Err() == nil {
						log.Printf("[audio] FFmpeg stdin write failed: %v", wErr)
						onFatal()
					}
					return
				}

				gotFrames = true
			}

			now := time.Now()
			if gotFrames {
				lastAudioTime = now
				lastSilenceTime = time.Time{}
				silenceFracFrames = 0
				continue
			}

			// Windows WASAPI loopback produces 0 packets while no audio stream is active on the endpoint.
			// Feed exact wall-clock-paced silence so FFmpeg and LiveKit Opus timestamps stay continuous.
			if now.Sub(lastAudioTime) >= 20*time.Millisecond {
				if lastSilenceTime.IsZero() {
					lastSilenceTime = lastAudioTime
				}
				elapsed := now.Sub(lastSilenceTime)
				if elapsed > 0 {
					exactFrames := float64(format.sampleRate)*elapsed.Seconds() + silenceFracFrames
					framesToWrite := int(exactFrames)
					if framesToWrite > maxSilenceFrames {
						framesToWrite = maxSilenceFrames
						silenceFracFrames = 0
					} else {
						silenceFracFrames = exactFrames - float64(framesToWrite)
					}
					if framesToWrite > 0 {
						lastSilenceTime = now
						if err := writeZeros(framesToWrite * format.frameBytes); err != nil {
							if ctx.Err() == nil {
								log.Printf("[audio] FFmpeg stdin silence write failed: %v", err)
								onFatal()
							}
							return
						}
					}
				}
			}
		}
	}
}

func buildAudioFFmpegArgs(format wasapiAudioFormat) []string {
	return []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-f", format.ffmpegFmt,
		"-ar", strconv.Itoa(format.sampleRate),
		"-ac", strconv.Itoa(format.channels),
		"-i", "pipe:0",
		"-c:a", "libopus",
		"-ar", "48000",
		"-ac", "2",
		"-b:a", "128k",
		"-vbr", "off",
		"-frame_duration", "20",
		"-application", "audio",
		"-page_duration", "20000",
		"-flush_packets", "1",
		"-f", "ogg",
		"pipe:1",
	}
}

func isOpusHeaderPage(pageData []byte, header *oggreader.OggPageHeader) bool {
	if len(pageData) == 0 {
		return true
	}
	if header != nil && header.GranulePosition == 0 {
		return true
	}
	if bytes.HasPrefix(pageData, []byte("OpusHead")) || bytes.HasPrefix(pageData, []byte("OpusTags")) {
		return true
	}
	return false
}

func startDesktopAudio(ctx context.Context, room *lksdk.Room, ffmpegPath string, targetHWND uint64) (stop func(), err error) {
	if room == nil || room.LocalParticipant == nil {
		return nil, fmt.Errorf("livekit room is not connected")
	}

	audioCtx, cancel := context.WithCancel(ctx)
	readyCh := make(chan wasapiInitResult, 1)
	writerCh := make(chan io.Writer, 1)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runWASAPILoopback(audioCtx, targetHWND, readyCh, writerCh, cancel)
	}()

	initRes := <-readyCh
	if initRes.err != nil {
		cancel()
		wg.Wait()
		return nil, initRes.err
	}

	audioTrack, err := lksdk.NewLocalTrack(webrtc.RTPCodecCapability{
		MimeType:  webrtc.MimeTypeOpus,
		ClockRate: 48000,
		Channels:  2,
	})
	if err != nil {
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("create audio track failed: %w", err)
	}

	pub, err := room.LocalParticipant.PublishTrack(audioTrack, &lksdk.TrackPublicationOptions{
		Name:       "screen_audio",
		Source:     livekit.TrackSource_SCREEN_SHARE_AUDIO,
		DisableDTX: true,
		Stereo:     true,
	})
	if err != nil {
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("publish screen_audio track failed: %w", err)
	}

	// Prefer embedded libopus in tachan_capture.dll (zero ffmpeg.exe dependency, 0ms pipe overhead)
	if opusW, oerr := newNativeOpusAudioWriter(initRes.format, audioTrack); oerr == nil {
		log.Printf("[audio] using embedded libopus (zero-FFmpeg, %dHz %dch %s -> 48kHz stereo 128kbps CBR + FEC)",
			initRes.format.sampleRate, initRes.format.channels, initRes.format.ffmpegFmt)
		writerCh <- opusW

		var stopOnce sync.Once
		stopped := make(chan struct{})
		stopFn := func() {
			stopOnce.Do(func() {
				defer close(stopped)
				cancel()
				_ = opusW.Close()
				wg.Wait()
				_ = room.LocalParticipant.UnpublishTrack(pub.SID())
			})
			<-stopped
		}
		go func() {
			<-audioCtx.Done()
			stopFn()
		}()
		return stopFn, nil
	} else {
		log.Printf("[audio] embedded libopus unavailable (%v), falling back to FFmpeg", oerr)
	}

	if ffmpegPath == "" {
		_ = room.LocalParticipant.UnpublishTrack(pub.SID())
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("embedded libopus unavailable and ffmpeg path is empty")
	}

	args := buildAudioFFmpegArgs(initRes.format)
	cmd := exec.Command(ffmpegPath, args...)
	configureHiddenCmd(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = room.LocalParticipant.UnpublishTrack(pub.SID())
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("create ffmpeg audio stdin pipe failed: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		_ = room.LocalParticipant.UnpublishTrack(pub.SID())
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("create ffmpeg audio stdout pipe failed: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = room.LocalParticipant.UnpublishTrack(pub.SID())
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("create ffmpeg audio stderr pipe failed: %w", err)
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = room.LocalParticipant.UnpublishTrack(pub.SID())
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("start ffmpeg audio (%s) failed: %w", ffmpegPath, err)
	}

	var closeStdinOnce sync.Once
	closeStdin := func() {
		closeStdinOnce.Do(func() {
			_ = stdin.Close()
		})
	}

	// Hand FFmpeg stdin to the WASAPI loopback goroutine so capture begins immediately.
	writerCh <- stdin

	wg.Add(1)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			log.Printf("[ffmpeg-audio] %s", sc.Text())
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()

		ogg, _, err := oggreader.NewWith(stdout)
		if err != nil {
			if audioCtx.Err() == nil {
				log.Printf("[audio] oggreader init failed: %v", err)
			}
			return
		}

		var lastGranule uint64
		for {
			if audioCtx.Err() != nil {
				return
			}
			pageData, pageHeader, err := ogg.ParseNextPage()
			if err != nil {
				if err != io.EOF && audioCtx.Err() == nil {
					log.Printf("[audio] oggreader parse error: %v", err)
				}
				return
			}
			if isOpusHeaderPage(pageData, pageHeader) {
				continue
			}

			var dur time.Duration
			if pageHeader != nil && pageHeader.GranulePosition != math.MaxUint64 {
				if pageHeader.GranulePosition > lastGranule {
					delta := pageHeader.GranulePosition - lastGranule
					dur = time.Duration(delta) * time.Second / 48000
				}
				lastGranule = pageHeader.GranulePosition
			}
			if dur <= 0 || dur > 200*time.Millisecond {
				dur = 20 * time.Millisecond
			}

			if err := audioTrack.WriteSample(media.Sample{
				Data:     pageData,
				Duration: dur,
			}, nil); err != nil {
				if audioCtx.Err() == nil {
					log.Printf("[audio] WriteSample failed: %v", err)
				}
				return
			}
		}
	}()

	var stopOnce sync.Once
	stopped := make(chan struct{})
	stopFn := func() {
		stopOnce.Do(func() {
			defer close(stopped)
			cancel()
			closeStdin()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			wg.Wait()
			_ = cmd.Wait()
			_ = room.LocalParticipant.UnpublishTrack(pub.SID())
		})
		<-stopped
	}

	// Ensure cancellation of parent ctx or internal failure still cleans up FFmpeg, COM, and track publication.
	go func() {
		<-audioCtx.Done()
		stopFn()
	}()

	return stopFn, nil
}
