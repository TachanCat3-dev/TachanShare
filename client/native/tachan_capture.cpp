#define NOMINMAX
#define WIN32_LEAN_AND_MEAN

#include <windows.h>
#include <unknwn.h>
#include <avrt.h>
#include <timeapi.h>
#include <d3d11.h>
#include <d3d11_4.h>
#include <dxgi1_2.h>
#include <mfapi.h>
#include <mfidl.h>
#include <mftransform.h>
#include <mferror.h>
#include <strmif.h>
#include <codecapi.h>
#include <Windows.Graphics.Capture.Interop.h>
#include <windows.graphics.directx.direct3d11.interop.h>

#include <winrt/base.h>
#include <winrt/Windows.Foundation.h>
#include <winrt/Windows.Graphics.Capture.h>
#include <winrt/Windows.Graphics.DirectX.h>
#include <winrt/Windows.Graphics.DirectX.Direct3D11.h>

#include <atomic>
#include <chrono>
#include <condition_variable>
#include <cstdint>
#include <cstdio>
#include <cstring>
#include <deque>
#include <memory>
#include <mutex>
#include <sstream>
#include <string>
#include <thread>
#include <vector>

#include "tachan_capture.h"
#include "opus.h"

namespace wg  = winrt::Windows::Graphics;
namespace wgc = winrt::Windows::Graphics::Capture;
namespace wgd = winrt::Windows::Graphics::DirectX;
namespace wgd11 = winrt::Windows::Graphics::DirectX::Direct3D11;

namespace {

struct ScopedTimerResolution {
    bool active = false;
    UINT periodMs;
    explicit ScopedTimerResolution(UINT ms) : periodMs(ms) {
        active = (timeBeginPeriod(periodMs) == TIMERR_NOERROR);
    }
    ~ScopedTimerResolution() {
        if (active) timeEndPeriod(periodMs);
    }
};

static std::string wideToUtf8(const wchar_t* wstr) {
    if (!wstr || !*wstr) return {};
    int len = WideCharToMultiByte(CP_UTF8, 0, wstr, -1, nullptr, 0, nullptr, nullptr);
    if (len <= 1) return {};
    std::string out(static_cast<size_t>(len - 1), '\0');
    WideCharToMultiByte(CP_UTF8, 0, wstr, -1, out.data(), len, nullptr, nullptr);
    return out;
}

static std::string jsonEscape(const std::string& s) {
    std::string out;
    out.reserve(s.size() + 8);
    for (unsigned char c : s) {
        switch (c) {
            case '"':  out += "\\\""; break;
            case '\\': out += "\\\\"; break;
            case '\b': out += "\\b"; break;
            case '\f': out += "\\f"; break;
            case '\n': out += "\\n"; break;
            case '\r': out += "\\r"; break;
            case '\t': out += "\\t"; break;
            default:
                if (c < 0x20) {
                    char buf[8];
                    std::snprintf(buf, sizeof(buf), "\\u%04x", c);
                    out += buf;
                } else {
                    out.push_back(static_cast<char>(c));
                }
        }
    }
    return out;
}

static void writeErr(char* buf, int32_t cap, const std::string& msg) {
    if (!buf || cap <= 0) return;
    size_t n = std::min<size_t>(msg.size(), static_cast<size_t>(cap - 1));
    std::memcpy(buf, msg.data(), n);
    buf[n] = '\0';
}

static bool ensureMfStarted() {
    static std::once_flag once;
    static bool ok = false;
    std::call_once(once, []() {
        ok = SUCCEEDED(MFStartup(MF_VERSION, MFSTARTUP_LITE));
    });
    return ok;
}

static std::string hrStr(const char* what, HRESULT hr) {
    char buf[160];
    std::snprintf(buf, sizeof(buf), "%s failed (hr=0x%08X)", what, static_cast<unsigned>(hr));
    return std::string(buf);
}

static GUID codecToSubtype(int32_t codec) {
    switch (codec) {
        case TC_CODEC_HEVC: return MFVideoFormat_HEVC;
        case TC_CODEC_AV1:  return MFVideoFormat_AV1;
        case TC_CODEC_H264:
        default:            return MFVideoFormat_H264;
    }
}

static const char* codecName(int32_t codec) {
    switch (codec) {
        case TC_CODEC_HEVC: return "hevc";
        case TC_CODEC_AV1:  return "av1";
        case TC_CODEC_H264:
        default:            return "h264";
    }
}

static int64_t qpcNow() {
    LARGE_INTEGER li{};
    QueryPerformanceCounter(&li);
    return li.QuadPart;
}

static int64_t qpcFreq() {
    static int64_t freq = []() {
        LARGE_INTEGER li{};
        QueryPerformanceFrequency(&li);
        return li.QuadPart > 0 ? li.QuadPart : 10000000LL;
    }();
    return freq;
}

static void computeOutputSize(int srcW, int srcH, int reqW, int reqH, int& outW, int& outH) {
    if (srcW < 16) srcW = 1920;
    if (srcH < 16) srcH = 1080;
    if (reqW <= 0 || reqH <= 0) {
        outW = std::max(16, srcW & ~7);
        outH = std::max(16, srcH & ~7);
        return;
    }
    if (srcW <= reqW && srcH <= reqH) {
        outW = std::max(16, srcW & ~7);
        outH = std::max(16, srcH & ~7);
        return;
    }
    double sx = static_cast<double>(reqW) / static_cast<double>(srcW);
    double sy = static_cast<double>(reqH) / static_cast<double>(srcH);
    double s = std::min(sx, sy);
    outW = std::max(16, static_cast<int>(srcW * s + 0.5) & ~7);
    outH = std::max(16, static_cast<int>(srcH * s + 0.5) & ~7);
}

struct EncodedPacket {
    std::vector<uint8_t> data;
    tc_packet_info info{};
};

/* Minimal Annex-B / AV1 OBU parser to verify keyframes & cache SPS/PPS/VPS */
struct BitstreamInspector {
    int32_t codec = TC_CODEC_H264;
    std::vector<uint8_t> vps;
    std::vector<uint8_t> sps;
    std::vector<uint8_t> pps;
    std::vector<uint8_t> av1SeqHdr;

    static size_t findStartCode(const uint8_t* p, size_t n, size_t pos, size_t& scLen) {
        for (size_t i = pos; i + 3 <= n; ++i) {
            if (p[i] == 0 && p[i + 1] == 0) {
                if (p[i + 2] == 1) {
                    scLen = 3;
                    return i;
                }
                if (i + 3 < n && p[i + 2] == 0 && p[i + 3] == 1) {
                    scLen = 4;
                    return i;
                }
            }
        }
        scLen = 0;
        return n;
    }

    uint32_t inspectAndFix(std::vector<uint8_t>& buf, bool mfCleanPoint) {
        uint32_t flags = mfCleanPoint ? TC_PKT_FLAG_KEYFRAME : 0u;
        if (buf.empty()) return flags;

        if (codec == TC_CODEC_AV1) {
            // Walk top-level OBUs to cache Sequence Header (type 1) and verify KEY_FRAME
            size_t pos = 0;
            while (pos < buf.size()) {
                size_t obuStart = pos;
                uint8_t hdr = buf[pos++];
                uint8_t obuType = (hdr >> 3) & 0x0F;
                bool hasExt = (hdr & 0x04) != 0;
                bool hasSize = (hdr & 0x02) != 0;
                if (hasExt) {
                    if (pos >= buf.size()) break;
                    pos++;
                }
                size_t payloadStart = pos;
                size_t obuEnd = buf.size();
                if (hasSize) {
                    uint64_t sz = 0;
                    int shift = 0;
                    bool ok = false;
                    while (pos < buf.size() && shift < 56) {
                        uint8_t b = buf[pos++];
                        sz |= static_cast<uint64_t>(b & 0x7F) << shift;
                        if ((b & 0x80) == 0) { ok = true; break; }
                        shift += 7;
                    }
                    if (!ok || sz > buf.size() - pos) break;
                    payloadStart = pos;
                    obuEnd = pos + static_cast<size_t>(sz);
                }
                if (obuType == 1) {
                    flags |= TC_PKT_FLAG_HAS_CONFIG;
                    av1SeqHdr.assign(buf.begin() + obuStart, buf.begin() + obuEnd);
                } else if ((obuType == 3 || obuType == 6) && payloadStart < obuEnd) {
                    uint8_t b = buf[payloadStart];
                    bool showExisting = (b & 0x80) != 0;
                    uint8_t frameType = (b >> 5) & 0x03;
                    if (!showExisting && frameType == 0) {
                        flags |= TC_PKT_FLAG_KEYFRAME;
                    }
                }
                if (!hasSize) break;
                pos = obuEnd;
            }
            if ((flags & TC_PKT_FLAG_KEYFRAME) != 0 && (flags & TC_PKT_FLAG_HAS_CONFIG) == 0 && !av1SeqHdr.empty()) {
                std::vector<uint8_t> prefixed;
                prefixed.reserve(av1SeqHdr.size() + buf.size());
                prefixed.insert(prefixed.end(), av1SeqHdr.begin(), av1SeqHdr.end());
                prefixed.insert(prefixed.end(), buf.begin(), buf.end());
                buf.swap(prefixed);
                flags |= TC_PKT_FLAG_HAS_CONFIG;
            }
            return flags;
        }

        // Annex-B scan for H.264 / HEVC
        bool hasIdr = false;
        bool hasSps = false;
        bool hasPps = false;
        bool hasVps = false;

        const uint8_t* p = buf.data();
        const size_t n = buf.size();
        size_t scLen = 0;
        size_t cur = findStartCode(p, n, 0, scLen);
        while (cur < n) {
            size_t nalStart = cur + scLen;
            size_t nextScLen = 0;
            size_t next = findStartCode(p, n, nalStart, nextScLen);
            if (nalStart < next) {
                if (codec == TC_CODEC_H264) {
                    uint8_t nt = p[nalStart] & 0x1F;
                    if (nt == 7) {
                        hasSps = true;
                        sps.assign(p + cur, p + next);
                    } else if (nt == 8) {
                        hasPps = true;
                        pps.assign(p + cur, p + next);
                    } else if (nt == 5) {
                        hasIdr = true;
                    }
                } else if (codec == TC_CODEC_HEVC) {
                    uint8_t nt = (p[nalStart] >> 1) & 0x3F;
                    if (nt == 32) {
                        hasVps = true;
                        vps.assign(p + cur, p + next);
                    } else if (nt == 33) {
                        hasSps = true;
                        sps.assign(p + cur, p + next);
                    } else if (nt == 34) {
                        hasPps = true;
                        pps.assign(p + cur, p + next);
                    } else if (nt == 19 || nt == 20 || nt == 21) {
                        hasIdr = true;
                    }
                }
            }
            cur = next;
            scLen = nextScLen;
        }

        if (hasIdr) flags |= TC_PKT_FLAG_KEYFRAME;
        if (hasSps && hasPps && (codec != TC_CODEC_HEVC || hasVps)) {
            flags |= TC_PKT_FLAG_HAS_CONFIG;
        } else if ((flags & TC_PKT_FLAG_KEYFRAME) != 0 && !sps.empty() && !pps.empty()) {
            // Ensure every IDR carries parameter sets for instant WebRTC viewer recovery
            std::vector<uint8_t> prefixed;
            prefixed.reserve(vps.size() + sps.size() + pps.size() + buf.size());
            if (codec == TC_CODEC_HEVC && !hasVps && !vps.empty()) {
                prefixed.insert(prefixed.end(), vps.begin(), vps.end());
            }
            if (!hasSps) prefixed.insert(prefixed.end(), sps.begin(), sps.end());
            if (!hasPps) prefixed.insert(prefixed.end(), pps.begin(), pps.end());
            prefixed.insert(prefixed.end(), buf.begin(), buf.end());
            buf.swap(prefixed);
            flags |= TC_PKT_FLAG_HAS_CONFIG;
        }
        return flags;
    }
};

struct Nv12Slot {
    winrt::com_ptr<ID3D11Texture2D> tex;
    winrt::com_ptr<ID3D11VideoProcessorOutputView> vpov;
};

struct CaptureSession;

/* COM callback receiving IMFMediaEventGenerator::BeginGetEvent notifications */
class MftEventCallback final : public IMFAsyncCallback {
public:
    explicit MftEventCallback(CaptureSession* owner) : owner_(owner) {}

    void detach() {
        std::lock_guard<std::mutex> lk(mu_);
        owner_ = nullptr;
    }

    STDMETHODIMP QueryInterface(REFIID riid, void** ppv) override {
        if (!ppv) return E_POINTER;
        if (riid == __uuidof(IUnknown) || riid == __uuidof(IMFAsyncCallback)) {
            *ppv = static_cast<IMFAsyncCallback*>(this);
            AddRef();
            return S_OK;
        }
        *ppv = nullptr;
        return E_NOINTERFACE;
    }
    STDMETHODIMP_(ULONG) AddRef() override { return ++refs_; }
    STDMETHODIMP_(ULONG) Release() override {
        ULONG r = --refs_;
        if (r == 0) delete this;
        return r;
    }
    STDMETHODIMP GetParameters(DWORD* flags, DWORD* queue) override {
        if (flags) *flags = 0;
        if (queue) *queue = MFASYNC_CALLBACK_QUEUE_MULTITHREADED;
        return S_OK;
    }
    STDMETHODIMP Invoke(IMFAsyncResult* pAsyncResult) override;

private:
    std::atomic<ULONG> refs_{1};
    std::mutex mu_;
    CaptureSession* owner_;
};

struct WgcCallbackGuard {
    std::mutex mu;
    CaptureSession* owner = nullptr;
    explicit WgcCallbackGuard(CaptureSession* o) : owner(o) {}
    void detach() {
        std::lock_guard<std::mutex> lk(mu);
        owner = nullptr;
    }
};

struct CaptureSession {
    tc_config cfg{};
    bool mfStarted = false;

    // D3D11 + Video Processor (shared across WGC & MFT via DXGI Device Manager)
    winrt::com_ptr<ID3D11Device> d3dDevice;
    winrt::com_ptr<ID3D11DeviceContext> d3dCtx;
    winrt::com_ptr<IMFDXGIDeviceManager> dxgiMgr;
    UINT resetToken = 0;

    winrt::com_ptr<ID3D11VideoDevice> videoDev;
    winrt::com_ptr<ID3D11VideoContext> videoCtx;
    winrt::com_ptr<ID3D11VideoProcessorEnumerator> vpEnum;
    winrt::com_ptr<ID3D11VideoProcessor> vp;
    winrt::com_ptr<ID3D11VideoProcessorInputView> bgraVpiv;
    ID3D11Texture2D* bgraVpivTex = nullptr;
    int vpSrcW = 0;
    int vpSrcH = 0;

    int outW = 0;
    int outH = 0;
    std::vector<Nv12Slot> nv12Pool;

    // WGC state
    wgd11::IDirect3DDevice winrtDevice{nullptr};
    wgc::GraphicsCaptureItem captureItem{nullptr};
    wgc::Direct3D11CaptureFramePool framePool{nullptr};
    wgc::GraphicsCaptureSession captureSession{nullptr};
    winrt::event_token frameArrivedToken{};
    winrt::event_token itemClosedToken{};
    std::shared_ptr<WgcCallbackGuard> wgcGuard;
    wg::SizeInt32 poolSize{0, 0};

    std::mutex texMu;
    winrt::com_ptr<ID3D11Texture2D> latestBgra;
    int latestBgraW = 0;
    int latestBgraH = 0;
    uint64_t capturedFrames = 0;

    // Media Foundation MFT encoder
    winrt::com_ptr<IMFTransform> mft;
    winrt::com_ptr<ICodecAPI> codecApi;
    winrt::com_ptr<IMFMediaEventGenerator> eventGen;
    winrt::com_ptr<MftEventCallback> eventCb;
    bool isAsyncMft = false;
    bool isHardwareMft = false;
    bool useD3d11Surface = false;
    bool mftProvidesSamples = false;
    DWORD mftOutBufSize = 0;
    std::string encoderName;
    BitstreamInspector inspector;

    // Async event & control synchronization
    std::mutex ctrlMu;
    std::condition_variable ctrlCv;
    std::atomic<bool> stopping{false};
    std::atomic<bool> workerError{false};
    std::atomic<bool> windowClosed{false};
    int needInputCount = 0;
    int haveOutputCount = 0;
    bool hasNewFrame = false;
    bool mftError = false;
    HRESULT lastMftHr = S_OK;

    std::atomic<int32_t> pendingBitrateKbps{0};
    std::atomic<int32_t> activeBitrateKbps{0};
    std::atomic<int32_t> pendingFps{0};
    std::atomic<int32_t> activeFps{60};
    std::atomic<bool> forceIdrPending{false};
    bool dropUntilKeyframe = false;

    // Latency tracking: PTS (100ns) -> submit QPC
    std::mutex tsMu;
    std::deque<std::pair<LONGLONG, int64_t>> submitTimes;

    // Output packet queue
    std::mutex pktMu;
    std::condition_variable pktCv;
    std::deque<EncodedPacket> pktQueue;
    bool pktClosed = false;

    // Counters
    std::atomic<uint64_t> framesSubmitted{0};
    std::atomic<uint64_t> packetsEmitted{0};
    std::atomic<uint64_t> keyframesEmitted{0};
    std::atomic<uint64_t> bitrateUpdates{0};
    std::atomic<uint64_t> forceIdrCalls{0};

    // Worker thread
    std::thread worker;
    std::mutex initMu;
    std::condition_variable initCv;
    bool initDone = false;
    bool initOk = false;
    std::string initErr;

    HRESULT setCodecU32(const GUID& key, uint32_t val) {
        if (!codecApi) return E_NOINTERFACE;
        VARIANT v{};
        v.vt = VT_UI4;
        v.ulVal = val;
        return codecApi->SetValue(&key, &v);
    }

    HRESULT setCodecBool(const GUID& key, bool val) {
        if (!codecApi) return E_NOINTERFACE;
        VARIANT v{};
        v.vt = VT_BOOL;
        v.boolVal = val ? VARIANT_TRUE : VARIANT_FALSE;
        return codecApi->SetValue(&key, &v);
    }

    uint32_t computeTightVbvBytes(uint32_t bps, int32_t fps) const {
        // CODECAPI_AVEncCommonBufferSize is specified in BYTES for H.264/HEVC/AV1 MFTs.
        // Tight ~4-frame VBV (~67ms @ 60fps, capped at 125ms) prevents large IDR/scene-change
        // micro-bursts from overflowing cross-ocean UDP queues and triggering false GCC overuse.
        int32_t safeFps = std::max<int32_t>(15, fps);
        uint64_t bytesPerSec = static_cast<uint64_t>(bps) / 8ull;
        uint64_t frameBudgetBytes = (bytesPerSec * 4ull) / static_cast<uint64_t>(safeFps);
        uint64_t maxVbvBytes = bytesPerSec / 8ull;
        uint32_t vbvBytes = static_cast<uint32_t>(std::min<uint64_t>(frameBudgetBytes, maxVbvBytes));
        return std::max<uint32_t>(vbvBytes, 32768u);
    }

    void applyCodecSettings(int32_t kbps, int32_t fps, int32_t gopSec) {
        uint32_t bps = static_cast<uint32_t>(std::max(200, kbps)) * 1000u;
        setCodecBool(CODECAPI_AVLowLatencyMode, true);
        // Prefer CBR for tight streaming bitrate control; fall back to LowDelayVBR if rejected
        if (FAILED(setCodecU32(CODECAPI_AVEncCommonRateControlMode, eAVEncCommonRateControlMode_CBR))) {
            setCodecU32(CODECAPI_AVEncCommonRateControlMode, eAVEncCommonRateControlMode_LowDelayVBR);
        }
        setCodecU32(CODECAPI_AVEncCommonMeanBitRate, bps);
        setCodecU32(CODECAPI_AVEncCommonMaxBitRate, bps);
        // Tight ~4-frame VBV (~67ms @ 60fps) for low-latency cross-border UDP streaming
        setCodecU32(CODECAPI_AVEncCommonBufferSize, computeTightVbvBytes(bps, fps));
        // Zero B-frames for minimum latency
        setCodecU32(CODECAPI_AVEncMPVDefaultBPictureCount, 0u);
        setCodecU32(CODECAPI_AVEncMPVGOPSize, static_cast<uint32_t>(std::max(1, fps * gopSec)));
        setCodecU32(CODECAPI_AVEncCommonQualityVsSpeed, 50u);
        if (cfg.codec == TC_CODEC_H264) {
            setCodecBool(CODECAPI_AVEncH264CABACEnable, true);
        }
    }

    bool initD3D11(std::string& err) {
        UINT flags = D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT;
        D3D_FEATURE_LEVEL levels[] = { D3D_FEATURE_LEVEL_11_1, D3D_FEATURE_LEVEL_11_0 };
        D3D_FEATURE_LEVEL chosen = D3D_FEATURE_LEVEL_11_0;
        HRESULT hr = D3D11CreateDevice(
            nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, flags,
            levels, ARRAYSIZE(levels), D3D11_SDK_VERSION,
            d3dDevice.put(), &chosen, d3dCtx.put()
        );
        if (FAILED(hr)) {
            err = hrStr("D3D11CreateDevice", hr);
            return false;
        }
        winrt::com_ptr<ID3D10Multithread> mt;
        if (SUCCEEDED(d3dDevice->QueryInterface(IID_PPV_ARGS(mt.put())))) {
            mt->SetMultithreadProtected(TRUE);
        }
        hr = MFCreateDXGIDeviceManager(&resetToken, dxgiMgr.put());
        if (FAILED(hr)) {
            err = hrStr("MFCreateDXGIDeviceManager", hr);
            return false;
        }
        hr = dxgiMgr->ResetDevice(d3dDevice.get(), resetToken);
        if (FAILED(hr)) {
            err = hrStr("IMFDXGIDeviceManager::ResetDevice", hr);
            return false;
        }
        hr = d3dDevice->QueryInterface(IID_PPV_ARGS(videoDev.put()));
        if (FAILED(hr)) {
            err = hrStr("QueryInterface(ID3D11VideoDevice)", hr);
            return false;
        }
        hr = d3dCtx->QueryInterface(IID_PPV_ARGS(videoCtx.put()));
        if (FAILED(hr)) {
            err = hrStr("QueryInterface(ID3D11VideoContext)", hr);
            return false;
        }
        return true;
    }

    bool initWgc(std::string& err) {
        winrt::com_ptr<IDXGIDevice> dxgiDev;
        HRESULT hr = d3dDevice->QueryInterface(IID_PPV_ARGS(dxgiDev.put()));
        if (FAILED(hr)) {
            err = hrStr("QueryInterface(IDXGIDevice)", hr);
            return false;
        }
        winrt::com_ptr<::IInspectable> insp;
        hr = CreateDirect3D11DeviceFromDXGIDevice(dxgiDev.get(), insp.put());
        if (FAILED(hr)) {
            err = hrStr("CreateDirect3D11DeviceFromDXGIDevice", hr);
            return false;
        }
        winrtDevice = insp.as<wgd11::IDirect3DDevice>();

        auto interop = winrt::get_activation_factory<wgc::GraphicsCaptureItem, IGraphicsCaptureItemInterop>();
        if (cfg.target_type == TC_TARGET_WINDOW) {
            HWND hwnd = reinterpret_cast<HWND>(static_cast<uintptr_t>(cfg.target_handle));
            if (!hwnd || !IsWindow(hwnd)) {
                err = "invalid target HWND";
                return false;
            }
            hr = interop->CreateForWindow(
                hwnd,
                winrt::guid_of<wgc::GraphicsCaptureItem>(),
                winrt::put_abi(captureItem)
            );
            if (FAILED(hr)) {
                err = hrStr("CreateForWindow", hr);
                return false;
            }
        } else {
            HMONITOR hmon = reinterpret_cast<HMONITOR>(static_cast<uintptr_t>(cfg.target_handle));
            if (!hmon) {
                POINT pt{0, 0};
                hmon = MonitorFromPoint(pt, MONITOR_DEFAULTTOPRIMARY);
            }
            hr = interop->CreateForMonitor(
                hmon,
                winrt::guid_of<wgc::GraphicsCaptureItem>(),
                winrt::put_abi(captureItem)
            );
            if (FAILED(hr)) {
                err = hrStr("CreateForMonitor", hr);
                return false;
            }
        }

        auto itemSize = captureItem.Size();
        if (itemSize.Width < 2 || itemSize.Height < 2) {
            err = "capture item has invalid dimensions";
            return false;
        }
        poolSize = itemSize;
        computeOutputSize(itemSize.Width, itemSize.Height, cfg.width, cfg.height, outW, outH);

        framePool = wgc::Direct3D11CaptureFramePool::CreateFreeThreaded(
            winrtDevice,
            wgd::DirectXPixelFormat::B8G8R8A8UIntNormalized,
            2,
            poolSize
        );
        captureSession = framePool.CreateCaptureSession(captureItem);
        try { captureSession.IsCursorCaptureEnabled(cfg.capture_cursor != 0); } catch (...) {}
        if (cfg.hide_border) {
            try { captureSession.IsBorderRequired(false); } catch (...) {}
        }

        wgcGuard = std::make_shared<WgcCallbackGuard>(this);
        auto guardForFrame = wgcGuard;
        frameArrivedToken = framePool.FrameArrived([guardForFrame](wgc::Direct3D11CaptureFramePool const& sender, winrt::Windows::Foundation::IInspectable const&) {
            std::lock_guard<std::mutex> lk(guardForFrame->mu);
            if (guardForFrame->owner) {
                guardForFrame->owner->onFrameArrived(sender);
            }
        });
        auto guardForClose = wgcGuard;
        itemClosedToken = captureItem.Closed([guardForClose](wgc::GraphicsCaptureItem const&, winrt::Windows::Foundation::IInspectable const&) {
            std::lock_guard<std::mutex> lk(guardForClose->mu);
            if (guardForClose->owner) {
                guardForClose->owner->windowClosed.store(true, std::memory_order_release);
                guardForClose->owner->stopping.store(true, std::memory_order_release);
                guardForClose->owner->ctrlCv.notify_all();
            }
        });

        captureSession.StartCapture();
        return true;
    }

    void onFrameArrived(wgc::Direct3D11CaptureFramePool const& sender) {
        if (stopping.load(std::memory_order_acquire)) return;
        auto frame = sender.TryGetNextFrame();
        if (!frame) return;

        auto contentSize = frame.ContentSize();
        auto surface = frame.Surface();
        if (!surface) return;

        auto access = surface.try_as<::Windows::Graphics::DirectX::Direct3D11::IDirect3DDxgiInterfaceAccess>();
        if (!access) return;
        winrt::com_ptr<ID3D11Texture2D> srcTex;
        if (FAILED(access->GetInterface(__uuidof(ID3D11Texture2D), srcTex.put_void())) || !srcTex) {
            return;
        }

        D3D11_TEXTURE2D_DESC desc{};
        srcTex->GetDesc(&desc);
        {
            std::lock_guard<std::mutex> lk(texMu);
            if (stopping.load(std::memory_order_acquire) || !d3dDevice || !d3dCtx) {
                return;
            }
            if (!latestBgra || latestBgraW != static_cast<int>(desc.Width) || latestBgraH != static_cast<int>(desc.Height)) {
                latestBgra = nullptr;
                D3D11_TEXTURE2D_DESC dstDesc{};
                dstDesc.Width = desc.Width;
                dstDesc.Height = desc.Height;
                dstDesc.MipLevels = 1;
                dstDesc.ArraySize = 1;
                dstDesc.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
                dstDesc.SampleDesc.Count = 1;
                dstDesc.Usage = D3D11_USAGE_DEFAULT;
                dstDesc.BindFlags = D3D11_BIND_SHADER_RESOURCE | D3D11_BIND_RENDER_TARGET;
                if (SUCCEEDED(d3dDevice->CreateTexture2D(&dstDesc, nullptr, latestBgra.put()))) {
                    latestBgraW = static_cast<int>(desc.Width);
                    latestBgraH = static_cast<int>(desc.Height);
                }
            }
            bool copied = false;
            if (latestBgra) {
                d3dCtx->CopyResource(latestBgra.get(), srcTex.get());
                capturedFrames++;
                copied = true;
            }
            if (copied) {
                std::lock_guard<std::mutex> clk(ctrlMu);
                hasNewFrame = true;
            }
        }
        ctrlCv.notify_one();

        if (contentSize.Width > 0 && contentSize.Height > 0 &&
            (contentSize.Width != poolSize.Width || contentSize.Height != poolSize.Height)) {
            poolSize = contentSize;
            try {
                framePool.Recreate(
                    winrtDevice,
                    wgd::DirectXPixelFormat::B8G8R8A8UIntNormalized,
                    2,
                    poolSize
                );
            } catch (...) {}
        }
    }

    bool ensureVideoProcessor(int srcW, int srcH, std::string& err) {
        if (vp && vpSrcW == srcW && vpSrcH == srcH) return true;
        bgraVpiv = nullptr;
        bgraVpivTex = nullptr;
        vp = nullptr;
        vpEnum = nullptr;

        D3D11_VIDEO_PROCESSOR_CONTENT_DESC cdesc{};
        cdesc.InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE;
        cdesc.InputFrameRate.Numerator = static_cast<UINT>(cfg.fps);
        cdesc.InputFrameRate.Denominator = 1;
        cdesc.InputWidth = static_cast<UINT>(srcW);
        cdesc.InputHeight = static_cast<UINT>(srcH);
        cdesc.OutputFrameRate.Numerator = static_cast<UINT>(cfg.fps);
        cdesc.OutputFrameRate.Denominator = 1;
        cdesc.OutputWidth = static_cast<UINT>(outW);
        cdesc.OutputHeight = static_cast<UINT>(outH);
        cdesc.Usage = D3D11_VIDEO_USAGE_PLAYBACK_NORMAL;

        HRESULT hr = videoDev->CreateVideoProcessorEnumerator(&cdesc, vpEnum.put());
        if (FAILED(hr)) {
            err = hrStr("CreateVideoProcessorEnumerator", hr);
            return false;
        }
        hr = videoDev->CreateVideoProcessor(vpEnum.get(), 0, vp.put());
        if (FAILED(hr)) {
            err = hrStr("CreateVideoProcessor", hr);
            return false;
        }

        // Disable auto-processing filters for crisp text / game edges
        videoCtx->VideoProcessorSetStreamAutoProcessingMode(vp.get(), 0, FALSE);

        // Input: full-range sRGB BGRA; Output: BT.709 studio-range NV12
        D3D11_VIDEO_PROCESSOR_COLOR_SPACE inCs{};
        inCs.Usage = 0;
        inCs.RGB_Range = 0; // 0-255
        inCs.YCbCr_Matrix = 1; // BT.709
        inCs.Nominal_Range = D3D11_VIDEO_PROCESSOR_NOMINAL_RANGE_0_255;
        videoCtx->VideoProcessorSetStreamColorSpace(vp.get(), 0, &inCs);

        D3D11_VIDEO_PROCESSOR_COLOR_SPACE outCs{};
        outCs.Usage = 0;
        outCs.RGB_Range = 0;
        outCs.YCbCr_Matrix = 1; // BT.709
        outCs.Nominal_Range = D3D11_VIDEO_PROCESSOR_NOMINAL_RANGE_16_235;
        videoCtx->VideoProcessorSetOutputColorSpace(vp.get(), &outCs);

        D3D11_VIDEO_COLOR bg{};
        bg.RGBA = {0.0f, 0.0f, 0.0f, 1.0f};
        videoCtx->VideoProcessorSetOutputBackgroundColor(vp.get(), FALSE, &bg);

        vpSrcW = srcW;
        vpSrcH = srcH;

        // Pre-allocate GPU NV12 surface pool (or rebuild VPOVs bound to the new vpEnum on resize)
        if (nv12Pool.empty()) {
            const int poolCount = 8;
            nv12Pool.resize(poolCount);
            for (int i = 0; i < poolCount; ++i) {
                if (!createNv12Slot(nv12Pool[i], err)) return false;
            }
        } else {
            D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC ovd{};
            ovd.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
            ovd.Texture2D.MipSlice = 0;
            for (auto& slot : nv12Pool) {
                slot.vpov = nullptr;
                hr = videoDev->CreateVideoProcessorOutputView(slot.tex.get(), vpEnum.get(), &ovd, slot.vpov.put());
                if (FAILED(hr)) {
                    err = hrStr("CreateVideoProcessorOutputView(rebuild)", hr);
                    return false;
                }
            }
        }
        return true;
    }

    bool createNv12Slot(Nv12Slot& slot, std::string& err) {
        D3D11_TEXTURE2D_DESC td{};
        td.Width = static_cast<UINT>(outW);
        td.Height = static_cast<UINT>(outH);
        td.MipLevels = 1;
        td.ArraySize = 1;
        td.Format = DXGI_FORMAT_NV12;
        td.SampleDesc.Count = 1;
        td.Usage = D3D11_USAGE_DEFAULT;
        td.BindFlags = D3D11_BIND_RENDER_TARGET;
        HRESULT hr = d3dDevice->CreateTexture2D(&td, nullptr, slot.tex.put());
        if (FAILED(hr)) {
            err = hrStr("CreateTexture2D(NV12)", hr);
            return false;
        }
        D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC ovd{};
        ovd.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
        ovd.Texture2D.MipSlice = 0;
        hr = videoDev->CreateVideoProcessorOutputView(slot.tex.get(), vpEnum.get(), &ovd, slot.vpov.put());
        if (FAILED(hr)) {
            err = hrStr("CreateVideoProcessorOutputView", hr);
            return false;
        }
        return true;
    }

    bool tryInitMftCandidate(IMFActivate* act, bool hw, std::string& err) {
        mft = nullptr;
        codecApi = nullptr;
        eventGen = nullptr;
        isAsyncMft = false;
        isHardwareMft = hw;
        useD3d11Surface = false;

        LPWSTR friendly = nullptr;
        UINT32 friendlyLen = 0;
        std::string name = hw ? "Hardware MFT" : "Software MFT";
        if (SUCCEEDED(act->GetAllocatedString(MFT_FRIENDLY_NAME_Attribute, &friendly, &friendlyLen)) && friendly) {
            name = wideToUtf8(friendly);
            CoTaskMemFree(friendly);
        }

        HRESULT hr = act->ActivateObject(IID_PPV_ARGS(mft.put()));
        if (FAILED(hr)) {
            err = name + ": " + hrStr("ActivateObject", hr);
            return false;
        }

        winrt::com_ptr<IMFAttributes> attrs;
        if (SUCCEEDED(mft->GetAttributes(attrs.put())) && attrs) {
            UINT32 asyncFlag = 0;
            if (SUCCEEDED(attrs->GetUINT32(MF_TRANSFORM_ASYNC, &asyncFlag)) && asyncFlag) {
                hr = attrs->SetUINT32(MF_TRANSFORM_ASYNC_UNLOCK, TRUE);
                if (FAILED(hr)) {
                    err = name + ": " + hrStr("MF_TRANSFORM_ASYNC_UNLOCK", hr);
                    return false;
                }
                isAsyncMft = true;
            }
            UINT32 d3d11Aware = 0;
            if (hw && SUCCEEDED(attrs->GetUINT32(MF_SA_D3D11_AWARE, &d3d11Aware)) && d3d11Aware) {
                hr = mft->ProcessMessage(MFT_MESSAGE_SET_D3D_MANAGER, reinterpret_cast<ULONG_PTR>(dxgiMgr.get()));
                if (FAILED(hr)) {
                    err = name + ": " + hrStr("MFT_MESSAGE_SET_D3D_MANAGER", hr);
                    return false;
                }
                useD3d11Surface = true;
            }
        }

        mft->QueryInterface(IID_PPV_ARGS(codecApi.put()));

        // Apply low-latency & GOP settings before SetOutputType (NVENC reads GOP/B-frames at type init)
        applyCodecSettings(cfg.bitrate_kbps, cfg.fps, cfg.gop_sec);

        // Configure Output Media Type
        winrt::com_ptr<IMFMediaType> outType;
        hr = MFCreateMediaType(outType.put());
        if (FAILED(hr)) { err = hrStr("MFCreateMediaType(out)", hr); return false; }

        GUID subtype = codecToSubtype(cfg.codec);
        uint32_t bps = static_cast<uint32_t>(std::max(200, cfg.bitrate_kbps)) * 1000u;
        outType->SetGUID(MF_MT_MAJOR_TYPE, MFMediaType_Video);
        outType->SetGUID(MF_MT_SUBTYPE, subtype);
        outType->SetUINT32(MF_MT_AVG_BITRATE, bps);
        outType->SetUINT32(MF_MT_INTERLACE_MODE, MFVideoInterlace_Progressive);
        MFSetAttributeSize(outType.get(), MF_MT_FRAME_SIZE, static_cast<UINT32>(outW), static_cast<UINT32>(outH));
        MFSetAttributeRatio(outType.get(), MF_MT_FRAME_RATE, static_cast<UINT32>(cfg.fps), 1);
        MFSetAttributeRatio(outType.get(), MF_MT_PIXEL_ASPECT_RATIO, 1, 1);

        if (cfg.codec == TC_CODEC_H264) {
            outType->SetUINT32(MF_MT_MPEG2_PROFILE, eAVEncH264VProfile_High);
        } else if (cfg.codec == TC_CODEC_HEVC) {
            outType->SetUINT32(MF_MT_MPEG2_PROFILE, eAVEncH265VProfile_Main_420_8);
        }

        hr = mft->SetOutputType(0, outType.get(), 0);
        if (FAILED(hr) && cfg.codec == TC_CODEC_H264) {
            outType->SetUINT32(MF_MT_MPEG2_PROFILE, eAVEncH264VProfile_Main);
            hr = mft->SetOutputType(0, outType.get(), 0);
        }
        if (FAILED(hr)) {
            outType->DeleteItem(MF_MT_MPEG2_PROFILE);
            hr = mft->SetOutputType(0, outType.get(), 0);
        }
        if (FAILED(hr)) {
            err = name + ": " + hrStr("SetOutputType", hr);
            return false;
        }

        // Configure Input Media Type (NV12)
        winrt::com_ptr<IMFMediaType> inType;
        for (DWORD idx = 0; ; ++idx) {
            winrt::com_ptr<IMFMediaType> avail;
            HRESULT ehr = mft->GetInputAvailableType(0, idx, avail.put());
            if (FAILED(ehr)) break;
            GUID st{};
            if (SUCCEEDED(avail->GetGUID(MF_MT_SUBTYPE, &st)) && st == MFVideoFormat_NV12) {
                inType = avail;
                break;
            }
        }
        if (!inType) {
            hr = MFCreateMediaType(inType.put());
            if (FAILED(hr)) { err = hrStr("MFCreateMediaType(in)", hr); return false; }
            inType->SetGUID(MF_MT_MAJOR_TYPE, MFMediaType_Video);
            inType->SetGUID(MF_MT_SUBTYPE, MFVideoFormat_NV12);
        }
        inType->SetUINT32(MF_MT_INTERLACE_MODE, MFVideoInterlace_Progressive);
        MFSetAttributeSize(inType.get(), MF_MT_FRAME_SIZE, static_cast<UINT32>(outW), static_cast<UINT32>(outH));
        MFSetAttributeRatio(inType.get(), MF_MT_FRAME_RATE, static_cast<UINT32>(cfg.fps), 1);
        MFSetAttributeRatio(inType.get(), MF_MT_PIXEL_ASPECT_RATIO, 1, 1);
        inType->SetUINT32(MF_MT_YUV_MATRIX, MFVideoTransferMatrix_BT709);
        inType->SetUINT32(MF_MT_VIDEO_PRIMARIES, MFVideoPrimaries_BT709);
        inType->SetUINT32(MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_709);
        inType->SetUINT32(MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235);

        hr = mft->SetInputType(0, inType.get(), 0);
        if (FAILED(hr)) {
            err = name + ": " + hrStr("SetInputType(NV12)", hr);
            return false;
        }

        // Re-apply ICodecAPI settings AFTER media type negotiation
        applyCodecSettings(cfg.bitrate_kbps, cfg.fps, cfg.gop_sec);

        MFT_OUTPUT_STREAM_INFO osi{};
        if (SUCCEEDED(mft->GetOutputStreamInfo(0, &osi))) {
            mftProvidesSamples = (osi.dwFlags & (MFT_OUTPUT_STREAM_PROVIDES_SAMPLES | MFT_OUTPUT_STREAM_CAN_PROVIDE_SAMPLES)) != 0;
            mftOutBufSize = osi.cbSize > 0 ? osi.cbSize : (1024u * 1024u);
        } else {
            mftProvidesSamples = false;
            mftOutBufSize = 1024u * 1024u;
        }

        if (isAsyncMft) {
            hr = mft->QueryInterface(IID_PPV_ARGS(eventGen.put()));
            if (FAILED(hr)) {
                err = name + ": " + hrStr("QueryInterface(IMFMediaEventGenerator)", hr);
                return false;
            }
            eventCb.attach(new MftEventCallback(this));
            hr = eventGen->BeginGetEvent(eventCb.get(), nullptr);
            if (FAILED(hr)) {
                err = name + ": " + hrStr("BeginGetEvent", hr);
                return false;
            }
        }

        hr = mft->ProcessMessage(MFT_MESSAGE_NOTIFY_BEGIN_STREAMING, 0);
        if (FAILED(hr)) {
            err = name + ": " + hrStr("MFT_MESSAGE_NOTIFY_BEGIN_STREAMING", hr);
            return false;
        }
        hr = mft->ProcessMessage(MFT_MESSAGE_NOTIFY_START_OF_STREAM, 0);
        if (FAILED(hr)) {
            err = name + ": " + hrStr("MFT_MESSAGE_NOTIFY_START_OF_STREAM", hr);
            return false;
        }

        encoderName = name;
        activeBitrateKbps.store(cfg.bitrate_kbps, std::memory_order_relaxed);
        inspector.codec = cfg.codec;
        return true;
    }

    bool initEncoder(std::string& err) {
        MFT_REGISTER_TYPE_INFO outInfo{ MFMediaType_Video, codecToSubtype(cfg.codec) };
        std::string lastErr = "no matching Media Foundation video encoder found";

        // Pass 1: Hardware Async MFTs (NVENC / AMF / Intel QSV via MF)
        {
            IMFActivate** acts = nullptr;
            UINT32 count = 0;
            UINT32 flags = MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_ASYNCMFT | MFT_ENUM_FLAG_SORTANDFILTER;
            HRESULT hr = MFTEnumEx(MFT_CATEGORY_VIDEO_ENCODER, flags, nullptr, &outInfo, &acts, &count);
            if (SUCCEEDED(hr) && count > 0) {
                for (UINT32 i = 0; i < count; ++i) {
                    if (tryInitMftCandidate(acts[i], true, lastErr)) {
                        for (UINT32 j = 0; j < count; ++j) acts[j]->Release();
                        CoTaskMemFree(acts);
                        return true;
                    }
                }
                for (UINT32 j = 0; j < count; ++j) acts[j]->Release();
                CoTaskMemFree(acts);
            }
        }

        // Pass 2: Sync Software MFT fallback (e.g. Microsoft H.264 Video Encoder MFT)
        {
            IMFActivate** acts = nullptr;
            UINT32 count = 0;
            UINT32 flags = MFT_ENUM_FLAG_SYNCMFT | MFT_ENUM_FLAG_SORTANDFILTER;
            HRESULT hr = MFTEnumEx(MFT_CATEGORY_VIDEO_ENCODER, flags, nullptr, &outInfo, &acts, &count);
            if (SUCCEEDED(hr) && count > 0) {
                for (UINT32 i = 0; i < count; ++i) {
                    if (tryInitMftCandidate(acts[i], false, lastErr)) {
                        for (UINT32 j = 0; j < count; ++j) acts[j]->Release();
                        CoTaskMemFree(acts);
                        return true;
                    }
                }
                for (UINT32 j = 0; j < count; ++j) acts[j]->Release();
                CoTaskMemFree(acts);
            }
        }

        err = lastErr;
        return false;
    }

    bool prepareNv12Sample(winrt::com_ptr<IMFSample>& outSample, LONGLONG pts100ns, LONGLONG dur100ns, std::string& err) {
        winrt::com_ptr<ID3D11Texture2D> bgra;
        int srcW = 0, srcH = 0;
        {
            std::lock_guard<std::mutex> lk(texMu);
            if (!latestBgra) return false;
            bgra = latestBgra;
            srcW = latestBgraW;
            srcH = latestBgraH;
        }

        if (!ensureVideoProcessor(srcW, srcH, err)) return false;

        // Pick a free NV12 surface from the GPU texture pool (refcount == 2: pool + vpov)
        Nv12Slot* chosen = nullptr;
        for (auto& slot : nv12Pool) {
            slot.tex->AddRef();
            ULONG refs = slot.tex->Release();
            if (refs <= 2) {
                chosen = &slot;
                break;
            }
        }
        Nv12Slot tempSlot;
        if (!chosen) {
            if (!createNv12Slot(tempSlot, err)) return false;
            chosen = &tempSlot;
        }

        // Reuse cached VideoProcessorInputView for the current BGRA texture
        HRESULT hr = S_OK;
        if (!bgraVpiv || bgraVpivTex != bgra.get()) {
            bgraVpiv = nullptr;
            bgraVpivTex = nullptr;
            D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC ivd{};
            ivd.FourCC = 0;
            ivd.ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D;
            ivd.Texture2D.MipSlice = 0;
            hr = videoDev->CreateVideoProcessorInputView(bgra.get(), vpEnum.get(), &ivd, bgraVpiv.put());
            if (FAILED(hr)) {
                err = hrStr("CreateVideoProcessorInputView", hr);
                return false;
            }
            bgraVpivTex = bgra.get();
        }

        // Aspect-preserving letterbox destination rect (exact full frame when aspect matches)
        RECT srcRect{0, 0, srcW, srcH};
        double sx = static_cast<double>(outW) / static_cast<double>(srcW);
        double sy = static_cast<double>(outH) / static_cast<double>(srcH);
        double s = std::min(sx, sy);
        int dstW = std::min(outW, std::max(2, static_cast<int>(srcW * s + 0.5) & ~1));
        int dstH = std::min(outH, std::max(2, static_cast<int>(srcH * s + 0.5) & ~1));
        int ox = ((outW - dstW) / 2) & ~1;
        int oy = ((outH - dstH) / 2) & ~1;
        RECT dstRect{ox, oy, ox + dstW, oy + dstH};
        RECT targetRect{0, 0, outW, outH};

        videoCtx->VideoProcessorSetStreamSourceRect(vp.get(), 0, TRUE, &srcRect);
        videoCtx->VideoProcessorSetStreamDestRect(vp.get(), 0, TRUE, &dstRect);
        videoCtx->VideoProcessorSetOutputTargetRect(vp.get(), TRUE, &targetRect);

        D3D11_VIDEO_PROCESSOR_STREAM stream{};
        stream.Enable = TRUE;
        stream.pInputSurface = bgraVpiv.get();

        {
            std::lock_guard<std::mutex> lk(texMu);
            hr = videoCtx->VideoProcessorBlt(vp.get(), chosen->vpov.get(), 0, 1, &stream);
            if (SUCCEEDED(hr)) {
                d3dCtx->Flush();
            }
        }
        if (FAILED(hr)) {
            err = hrStr("VideoProcessorBlt", hr);
            return false;
        }

        // Wrap GPU NV12 texture into IMFSample (zero CPU copy when MFT accepted D3D11 manager)
        winrt::com_ptr<IMFMediaBuffer> mfBuf;
        if (useD3d11Surface) {
            hr = MFCreateDXGISurfaceBuffer(__uuidof(ID3D11Texture2D), chosen->tex.get(), 0, FALSE, mfBuf.put());
            if (FAILED(hr)) {
                err = hrStr("MFCreateDXGISurfaceBuffer", hr);
                return false;
            }
            winrt::com_ptr<IMF2DBuffer> buf2d;
            DWORD len = 0;
            if (SUCCEEDED(mfBuf->QueryInterface(IID_PPV_ARGS(buf2d.put()))) &&
                SUCCEEDED(buf2d->GetContiguousLength(&len))) {
                mfBuf->SetCurrentLength(len);
            } else {
                mfBuf->SetCurrentLength(static_cast<DWORD>(outW * outH * 3 / 2));
            }
        } else {
            // Software MFT fallback: copy NV12 to staging buffer in system RAM
            D3D11_TEXTURE2D_DESC sd{};
            chosen->tex->GetDesc(&sd);
            sd.Usage = D3D11_USAGE_STAGING;
            sd.BindFlags = 0;
            sd.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
            winrt::com_ptr<ID3D11Texture2D> staging;
            hr = d3dDevice->CreateTexture2D(&sd, nullptr, staging.put());
            if (FAILED(hr)) { err = hrStr("CreateTexture2D(staging)", hr); return false; }
            {
                std::lock_guard<std::mutex> lk(texMu);
                d3dCtx->CopyResource(staging.get(), chosen->tex.get());
            }
            D3D11_MAPPED_SUBRESOURCE mapped{};
            hr = d3dCtx->Map(staging.get(), 0, D3D11_MAP_READ, 0, &mapped);
            if (FAILED(hr)) { err = hrStr("Map(staging)", hr); return false; }
            DWORD totalBytes = static_cast<DWORD>(outW * outH * 3 / 2);
            hr = MFCreateMemoryBuffer(totalBytes, mfBuf.put());
            if (SUCCEEDED(hr)) {
                BYTE* dstPtr = nullptr;
                if (SUCCEEDED(mfBuf->Lock(&dstPtr, nullptr, nullptr))) {
                    const BYTE* srcPtr = static_cast<const BYTE*>(mapped.pData);
                    for (int y = 0; y < outH; ++y) {
                        std::memcpy(dstPtr + y * outW, srcPtr + y * mapped.RowPitch, outW);
                    }
                    BYTE* dstUV = dstPtr + outW * outH;
                    const BYTE* srcUV = srcPtr + outH * mapped.RowPitch;
                    for (int y = 0; y < outH / 2; ++y) {
                        std::memcpy(dstUV + y * outW, srcUV + y * mapped.RowPitch, outW);
                    }
                    mfBuf->Unlock();
                    mfBuf->SetCurrentLength(totalBytes);
                }
            }
            d3dCtx->Unmap(staging.get(), 0);
            if (FAILED(hr)) { err = hrStr("MFCreateMemoryBuffer", hr); return false; }
        }

        winrt::com_ptr<IMFSample> sample;
        hr = MFCreateSample(sample.put());
        if (FAILED(hr)) { err = hrStr("MFCreateSample", hr); return false; }
        sample->AddBuffer(mfBuf.get());
        sample->SetSampleTime(pts100ns);
        sample->SetSampleDuration(dur100ns);
        outSample = sample;
        return true;
    }

    void applyDynamicControlsBeforeInput() {
        // 1. 0ms Live Bitrate Reconfiguration (with proportional tight VBV update)
        int32_t newKbps = pendingBitrateKbps.exchange(0, std::memory_order_acq_rel);
        if (newKbps > 0) {
            uint32_t bps = static_cast<uint32_t>(std::max(200, newKbps)) * 1000u;
            int32_t curFps = activeFps.load(std::memory_order_relaxed);
            setCodecU32(CODECAPI_AVEncCommonMeanBitRate, bps);
            setCodecU32(CODECAPI_AVEncCommonMaxBitRate, bps);
            setCodecU32(CODECAPI_AVEncCommonBufferSize, computeTightVbvBytes(bps, curFps));
            activeBitrateKbps.store(newKbps, std::memory_order_relaxed);
            bitrateUpdates.fetch_add(1, std::memory_order_relaxed);
        }
        // 2. Immediate 1-frame IDR Keyframe for RTCP PLI
        if (forceIdrPending.exchange(false, std::memory_order_acq_rel)) {
            setCodecU32(CODECAPI_AVEncVideoForceKeyFrame, 1u);
            forceIdrCalls.fetch_add(1, std::memory_order_relaxed);
        }
    }

    bool drainOneOutput() {
        MFT_OUTPUT_DATA_BUFFER odb{};
        odb.dwStreamID = 0;
        winrt::com_ptr<IMFSample> allocSample;
        if (!mftProvidesSamples) {
            if (FAILED(MFCreateSample(allocSample.put()))) return false;
            winrt::com_ptr<IMFMediaBuffer> buf;
            if (FAILED(MFCreateMemoryBuffer(mftOutBufSize, buf.put()))) return false;
            allocSample->AddBuffer(buf.get());
            odb.pSample = allocSample.get();
        }

        DWORD status = 0;
        HRESULT hr = mft->ProcessOutput(0, 1, &odb, &status);
        if (odb.pEvents) {
            odb.pEvents->Release();
            odb.pEvents = nullptr;
        }

        if (hr == MF_E_TRANSFORM_STREAM_CHANGE) {
            winrt::com_ptr<IMFMediaType> newOut;
            if (SUCCEEDED(mft->GetOutputAvailableType(0, 0, newOut.put()))) {
                mft->SetOutputType(0, newOut.get(), 0);
            }
            MFT_OUTPUT_STREAM_INFO osi{};
            if (SUCCEEDED(mft->GetOutputStreamInfo(0, &osi))) {
                mftProvidesSamples = (osi.dwFlags & (MFT_OUTPUT_STREAM_PROVIDES_SAMPLES | MFT_OUTPUT_STREAM_CAN_PROVIDE_SAMPLES)) != 0;
                if (osi.cbSize > 0) mftOutBufSize = osi.cbSize;
            }
            return false;
        }
        if (hr == MF_E_TRANSFORM_NEED_MORE_INPUT || FAILED(hr)) {
            return false;
        }

        IMFSample* sample = odb.pSample;
        if (!sample) return false;

        // Take ownership if MFT allocated it
        winrt::com_ptr<IMFSample> ownedSample;
        if (mftProvidesSamples) {
            ownedSample.attach(sample);
        }

        winrt::com_ptr<IMFMediaBuffer> contig;
        if (SUCCEEDED(sample->ConvertToContiguousBuffer(contig.put())) && contig) {
            BYTE* ptr = nullptr;
            DWORD curLen = 0;
            if (SUCCEEDED(contig->Lock(&ptr, nullptr, &curLen)) && ptr && curLen > 0) {
                EncodedPacket pkt;
                pkt.data.assign(ptr, ptr + curLen);
                contig->Unlock();

                LONGLONG st100 = 0;
                sample->GetSampleTime(&st100);
                UINT32 cleanPt = 0;
                sample->GetUINT32(MFSampleExtension_CleanPoint, &cleanPt);

                // Compute encode latency from matching submit timestamp
                float encMs = 0.0f;
                int64_t nowQpc = qpcNow();
                {
                    std::lock_guard<std::mutex> lk(tsMu);
                    while (!submitTimes.empty() && submitTimes.front().first < st100) {
                        submitTimes.pop_front();
                    }
                    if (!submitTimes.empty() && submitTimes.front().first == st100) {
                        encMs = static_cast<float>((nowQpc - submitTimes.front().second) * 1000.0 / static_cast<double>(qpcFreq()));
                        submitTimes.pop_front();
                    }
                }

                uint32_t flags = inspector.inspectAndFix(pkt.data, cleanPt != 0);
                pkt.info.pts_us = st100 > 0 ? static_cast<uint64_t>(st100 / 10) : 0;
                pkt.info.size = static_cast<uint32_t>(pkt.data.size());
                pkt.info.flags = flags;
                pkt.info.width = outW;
                pkt.info.height = outH;
                pkt.info.encode_ms = encMs;

                packetsEmitted.fetch_add(1, std::memory_order_relaxed);
                if (flags & TC_PKT_FLAG_KEYFRAME) {
                    keyframesEmitted.fetch_add(1, std::memory_order_relaxed);
                }

                {
                    std::lock_guard<std::mutex> lk(pktMu);
                    // Keep queue strictly bounded (~200ms @ 60fps) for real-time low latency.
                    // On overflow, drop stale frames cleanly and discard P-frames until a fresh IDR arrives.
                    if (pktQueue.size() >= 12) {
                        pktQueue.clear();
                        dropUntilKeyframe = true;
                        if ((flags & TC_PKT_FLAG_KEYFRAME) == 0) {
                            forceIdrPending.store(true, std::memory_order_release);
                        }
                    }
                    if (dropUntilKeyframe) {
                        if ((flags & TC_PKT_FLAG_KEYFRAME) == 0) {
                            return true;
                        }
                        dropUntilKeyframe = false;
                    }
                    pktQueue.push_back(std::move(pkt));
                }
                pktCv.notify_one();
            } else if (ptr) {
                contig->Unlock();
            }
        }
        return true;
    }

    void workerMain() {
        winrt::init_apartment(winrt::apartment_type::multi_threaded);

        ScopedTimerResolution timerRes(1);
        DWORD mmcssTaskIdx = 0;
        HANDLE mmcssHandle = AvSetMmThreadCharacteristicsW(L"Pro Audio", &mmcssTaskIdx);

        std::string err;
        bool ok = false;
        if (ensureMfStarted()) {
            if (initD3D11(err) && initWgc(err) && initEncoder(err)) {
                ok = true;
            }
        } else {
            err = "MFStartup failed";
        }

        {
            std::lock_guard<std::mutex> lk(initMu);
            initOk = ok;
            initErr = err;
            initDone = true;
        }
        initCv.notify_all();

        if (!ok) {
            cleanup();
            if (mmcssHandle) AvRevertMmThreadCharacteristics(mmcssHandle);
            winrt::uninit_apartment();
            return;
        }

        // Wait briefly for the very first WGC frame to arrive (up to 1.5s)
        int64_t startWait = qpcNow();
        while (!stopping.load(std::memory_order_acquire)) {
            {
                std::lock_guard<std::mutex> lk(texMu);
                if (latestBgra) break;
            }
            if ((qpcNow() - startWait) * 1000 / qpcFreq() > 1500) break;
            Sleep(5);
        }

        const int64_t freq = qpcFreq();
        int64_t safeFps = std::max<int64_t>(1, cfg.fps);
        activeFps.store(static_cast<int32_t>(safeFps), std::memory_order_relaxed);
        int64_t frameIntervalQpc = freq / safeFps;
        int64_t earlySlackQpc = frameIntervalQpc / 6; // ~2.7ms early wake on fresh WGC VSync frame
        LONGLONG frameDur100ns = 10000000LL / safeFps;
        int64_t baseQpc = qpcNow();
        int64_t nextFrameQpc = baseQpc;
        int64_t scheduledFrames = 0;
        int consecutivePrepFails = 0;
        int consecutiveInputFails = 0;

        HANDLE hTimer = CreateWaitableTimerExW(nullptr, nullptr, CREATE_WAITABLE_TIMER_HIGH_RESOLUTION, TIMER_ALL_ACCESS);

        while (!stopping.load(std::memory_order_acquire)) {
            int32_t nextFps = pendingFps.exchange(0, std::memory_order_acq_rel);
            if (nextFps > 0 && nextFps != safeFps) {
                safeFps = nextFps;
                activeFps.store(nextFps, std::memory_order_relaxed);
                frameIntervalQpc = freq / safeFps;
                earlySlackQpc = frameIntervalQpc / 6;
                frameDur100ns = 10000000LL / safeFps;
                baseQpc = qpcNow();
                scheduledFrames = 0;
                nextFrameQpc = baseQpc;
                uint32_t curBps = static_cast<uint32_t>(std::max<int32_t>(200, activeBitrateKbps.load(std::memory_order_relaxed))) * 1000u;
                setCodecU32(CODECAPI_AVEncCommonBufferSize, computeTightVbvBytes(curBps, nextFps));
                setCodecU32(CODECAPI_AVEncMPVGOPSize, static_cast<uint32_t>(std::max(1, nextFps * cfg.gop_sec)));
            }
            if (d3dDevice && FAILED(d3dDevice->GetDeviceRemovedReason())) {
                workerError.store(true, std::memory_order_release);
                break;
            }
            if (isAsyncMft) {
                // First drain any available encoded outputs immediately
                bool didWork = false;
                while (!stopping.load(std::memory_order_acquire)) {
                    bool hasOut = false;
                    {
                        std::lock_guard<std::mutex> lk(ctrlMu);
                        if (mftError) break;
                        if (haveOutputCount > 0) {
                            haveOutputCount--;
                            hasOut = true;
                        }
                    }
                    if (!hasOut) break;
                    drainOneOutput();
                    didWork = true;
                }

                bool needIn = false;
                bool freshFrame = false;
                bool errFlag = false;
                {
                    std::lock_guard<std::mutex> lk(ctrlMu);
                    errFlag = mftError;
                    needIn = (needInputCount > 0);
                    freshFrame = hasNewFrame;
                }
                if (errFlag) {
                    workerError.store(true, std::memory_order_release);
                    break;
                }

                int64_t now = qpcNow();
                bool idrDue = forceIdrPending.load(std::memory_order_acquire);
                bool freshDue = freshFrame && (now >= nextFrameQpc - earlySlackQpc);
                bool timerDue = (now >= nextFrameQpc);
                if (needIn && (idrDue || freshDue || timerDue)) {
                    {
                        std::lock_guard<std::mutex> lk(ctrlMu);
                        if (needInputCount > 0) {
                            needInputCount--;
                            hasNewFrame = false;
                        } else {
                            needIn = false;
                        }
                    }
                    if (needIn) {
                        LONGLONG pts100 = (now - baseQpc) * 10000000LL / freq;
                        winrt::com_ptr<IMFSample> sample;
                        std::string serr;
                        if (prepareNv12Sample(sample, pts100, frameDur100ns, serr)) {
                            consecutivePrepFails = 0;
                            applyDynamicControlsBeforeInput();
                            {
                                std::lock_guard<std::mutex> lk(tsMu);
                                if (submitTimes.size() > 64) submitTimes.pop_front();
                                submitTimes.emplace_back(pts100, qpcNow());
                            }
                            HRESULT hr = mft->ProcessInput(0, sample.get(), 0);
                            if (SUCCEEDED(hr)) {
                                consecutiveInputFails = 0;
                                framesSubmitted.fetch_add(1, std::memory_order_relaxed);
                            } else if (hr != MF_E_NOTACCEPTING) {
                                consecutiveInputFails++;
                                if (consecutiveInputFails >= 6) {
                                    workerError.store(true, std::memory_order_release);
                                    break;
                                }
                            }
                        } else {
                            consecutivePrepFails++;
                            if (consecutivePrepFails >= 6 || (d3dDevice && FAILED(d3dDevice->GetDeviceRemovedReason()))) {
                                workerError.store(true, std::memory_order_release);
                                break;
                            }
                        }
                        // Exact rational cadence keeps long-term FPS locked to active fps (zero PLL drift)
                        // while earlySlackQpc lets fresh WGC frames encode immediately on VSync arrival.
                        scheduledFrames++;
                        nextFrameQpc = baseQpc + (scheduledFrames * freq) / safeFps;
                        if (nextFrameQpc < now - frameIntervalQpc) {
                            // Real stall recovery: resync schedule cleanly to now
                            scheduledFrames = ((now - baseQpc) * safeFps) / freq + 1;
                            nextFrameQpc = baseQpc + (scheduledFrames * freq) / safeFps;
                        }
                        didWork = true;
                    }
                }

                if (!didWork) {
                    int64_t targetWake = freshFrame ? (nextFrameQpc - earlySlackQpc) : nextFrameQpc;
                    int64_t waitUs = (targetWake - qpcNow()) * 1000000LL / freq;
                    if (needIn && waitUs <= 0) {
                        continue;
                    }
                    if (!needIn || waitUs <= 0) waitUs = 3000;
                    if (waitUs > 4000) waitUs = 4000;
                    std::unique_lock<std::mutex> lk(ctrlMu);
                    ctrlCv.wait_for(lk, std::chrono::microseconds(waitUs), [&]() {
                        return stopping.load(std::memory_order_acquire) ||
                               mftError ||
                               pendingFps.load(std::memory_order_relaxed) > 0 ||
                               haveOutputCount > 0 ||
                               (needInputCount > 0 && (forceIdrPending.load(std::memory_order_acquire) || (!freshFrame && hasNewFrame)));
                    });
                }
            } else {
                // Synchronous MFT loop (software fallback)
                int64_t now = qpcNow();
                if (now < nextFrameQpc && !forceIdrPending.load(std::memory_order_acquire)) {
                    int64_t wait100ns = (nextFrameQpc - now) * 10000000LL / freq;
                    if (hTimer && wait100ns > 1000) {
                        LARGE_INTEGER due{};
                        due.QuadPart = -wait100ns;
                        SetWaitableTimer(hTimer, &due, 0, nullptr, nullptr, FALSE);
                        WaitForSingleObject(hTimer, 20);
                    } else {
                        Sleep(1);
                    }
                    continue;
                }
                LONGLONG pts100 = (now - baseQpc) * 10000000LL / freq;
                winrt::com_ptr<IMFSample> sample;
                std::string serr;
                if (prepareNv12Sample(sample, pts100, frameDur100ns, serr)) {
                    consecutivePrepFails = 0;
                    applyDynamicControlsBeforeInput();
                    {
                        std::lock_guard<std::mutex> lk(tsMu);
                        if (submitTimes.size() > 64) submitTimes.pop_front();
                        submitTimes.emplace_back(pts100, qpcNow());
                    }
                    HRESULT hr = mft->ProcessInput(0, sample.get(), 0);
                    if (SUCCEEDED(hr)) {
                        consecutiveInputFails = 0;
                        framesSubmitted.fetch_add(1, std::memory_order_relaxed);
                    } else if (hr != MF_E_NOTACCEPTING) {
                        consecutiveInputFails++;
                        if (consecutiveInputFails >= 6) {
                            workerError.store(true, std::memory_order_release);
                            break;
                        }
                    }
                    while (drainOneOutput()) {}
                } else {
                    consecutivePrepFails++;
                    if (consecutivePrepFails >= 6 || (d3dDevice && FAILED(d3dDevice->GetDeviceRemovedReason()))) {
                        workerError.store(true, std::memory_order_release);
                        break;
                    }
                }
                nextFrameQpc += frameIntervalQpc;
                if (nextFrameQpc < now - frameIntervalQpc) {
                    nextFrameQpc = now + frameIntervalQpc;
                }
            }
        }

        if (hTimer) CloseHandle(hTimer);

        {
            std::lock_guard<std::mutex> lk(pktMu);
            pktClosed = true;
        }
        pktCv.notify_all();

        cleanup();
        if (mmcssHandle) AvRevertMmThreadCharacteristics(mmcssHandle);
        winrt::uninit_apartment();
    }

    void cleanup() {
        stopping.store(true, std::memory_order_release);

        if (wgcGuard) {
            wgcGuard->detach();
        }
        if (captureSession) {
            try { captureSession.Close(); } catch (...) {}
            captureSession = nullptr;
        }
        if (framePool) {
            try { framePool.FrameArrived(frameArrivedToken); } catch (...) {}
            try { framePool.Close(); } catch (...) {}
            framePool = nullptr;
        }
        if (captureItem) {
            try { captureItem.Closed(itemClosedToken); } catch (...) {}
            captureItem = nullptr;
        }
        winrtDevice = nullptr;

        if (eventCb) {
            eventCb->detach();
        }
        if (mft) {
            mft->ProcessMessage(MFT_MESSAGE_COMMAND_FLUSH, 0);
            mft->ProcessMessage(MFT_MESSAGE_NOTIFY_END_STREAMING, 0);
            winrt::com_ptr<IMFShutdown> shut;
            if (SUCCEEDED(mft->QueryInterface(IID_PPV_ARGS(shut.put())))) {
                shut->Shutdown();
            }
        }
        eventGen = nullptr;
        eventCb = nullptr;
        codecApi = nullptr;
        mft = nullptr;

        {
            std::lock_guard<std::mutex> lk(texMu);
            nv12Pool.clear();
            bgraVpiv = nullptr;
            bgraVpivTex = nullptr;
            vp = nullptr;
            vpEnum = nullptr;
            videoCtx = nullptr;
            videoDev = nullptr;
            latestBgra = nullptr;
            dxgiMgr = nullptr;
            d3dCtx = nullptr;
            d3dDevice = nullptr;
        }

        if (mfStarted) {
            MFShutdown();
            mfStarted = false;
        }
    }
};

STDMETHODIMP MftEventCallback::Invoke(IMFAsyncResult* pAsyncResult) {
    std::lock_guard<std::mutex> guard(mu_);
    if (!owner_ || owner_->stopping.load(std::memory_order_acquire)) {
        return S_OK;
    }
    winrt::com_ptr<IMFMediaEvent> ev;
    HRESULT hr = owner_->eventGen ? owner_->eventGen->EndGetEvent(pAsyncResult, ev.put()) : E_ABORT;
    if (FAILED(hr) || !ev) {
        return S_OK;
    }
    MediaEventType met = MEUnknown;
    ev->GetType(&met);
    HRESULT evStatus = S_OK;
    ev->GetStatus(&evStatus);

    {
        std::lock_guard<std::mutex> lk(owner_->ctrlMu);
        if (FAILED(evStatus) || met == MEError) {
            owner_->mftError = true;
            owner_->lastMftHr = FAILED(evStatus) ? evStatus : E_FAIL;
        } else if (met == METransformNeedInput) {
            owner_->needInputCount++;
        } else if (met == METransformHaveOutput) {
            owner_->haveOutputCount++;
        }
    }
    owner_->ctrlCv.notify_all();

    if (!owner_->stopping.load(std::memory_order_acquire) && owner_->eventGen && !owner_->mftError) {
        owner_->eventGen->BeginGetEvent(this, nullptr);
    }
    return S_OK;
}

} // namespace

extern "C" {

TC_API int32_t tc_probe_encoders(char* out_json, int32_t out_cap) {
    HRESULT coHr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
    bool needUninit = SUCCEEDED(coHr);
    bool mfOk = ensureMfStarted();

    std::ostringstream oss;
    oss << "{\"codecs\":{";
    const int32_t codecs[3] = { TC_CODEC_H264, TC_CODEC_HEVC, TC_CODEC_AV1 };
    for (int ci = 0; ci < 3; ++ci) {
        if (ci > 0) oss << ",";
        oss << "\"" << codecName(codecs[ci]) << "\":[";
        MFT_REGISTER_TYPE_INFO outInfo{ MFMediaType_Video, codecToSubtype(codecs[ci]) };
        bool first = true;

        auto appendList = [&](UINT32 flags, bool hw) {
            if (!mfOk) return;
            IMFActivate** acts = nullptr;
            UINT32 count = 0;
            if (SUCCEEDED(MFTEnumEx(MFT_CATEGORY_VIDEO_ENCODER, flags, nullptr, &outInfo, &acts, &count))) {
                for (UINT32 i = 0; i < count; ++i) {
                    LPWSTR friendly = nullptr;
                    UINT32 len = 0;
                    std::string name = hw ? "HW MFT" : "SW MFT";
                    if (SUCCEEDED(acts[i]->GetAllocatedString(MFT_FRIENDLY_NAME_Attribute, &friendly, &len)) && friendly) {
                        name = wideToUtf8(friendly);
                        CoTaskMemFree(friendly);
                    }
                    if (!first) oss << ",";
                    first = false;
                    oss << "{\"name\":\"" << jsonEscape(name) << "\",\"hardware\":" << (hw ? "true" : "false") << "}";
                    acts[i]->Release();
                }
                CoTaskMemFree(acts);
            }
        };

        appendList(MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_ASYNCMFT | MFT_ENUM_FLAG_SORTANDFILTER, true);
        appendList(MFT_ENUM_FLAG_SYNCMFT | MFT_ENUM_FLAG_SORTANDFILTER, false);
        oss << "]";
    }
    oss << "}}";

    if (needUninit) CoUninitialize();

    std::string s = oss.str();
    if (out_json && out_cap > 0) {
        size_t n = std::min<size_t>(s.size(), static_cast<size_t>(out_cap - 1));
        std::memcpy(out_json, s.data(), n);
        out_json[n] = '\0';
        return static_cast<int32_t>(n);
    }
    return static_cast<int32_t>(s.size());
}

TC_API void* tc_start(const tc_config* cfg, char* err_buf, int32_t err_cap) {
    if (!cfg) {
        writeErr(err_buf, err_cap, "null config");
        return nullptr;
    }
    auto sess = std::make_unique<CaptureSession>();
    sess->cfg = *cfg;
    if (sess->cfg.fps <= 0) sess->cfg.fps = 60;
    if (sess->cfg.bitrate_kbps <= 0) sess->cfg.bitrate_kbps = 8000;
    if (sess->cfg.gop_sec <= 0) sess->cfg.gop_sec = 2;
    sess->activeFps.store(sess->cfg.fps, std::memory_order_relaxed);
    sess->activeBitrateKbps.store(sess->cfg.bitrate_kbps, std::memory_order_relaxed);

    CaptureSession* raw = sess.get();
    sess->worker = std::thread([raw]() { raw->workerMain(); });

    {
        std::unique_lock<std::mutex> lk(sess->initMu);
        sess->initCv.wait(lk, [&]() { return sess->initDone; });
    }
    if (!sess->initOk) {
        writeErr(err_buf, err_cap, sess->initErr);
        if (sess->worker.joinable()) sess->worker.join();
        return nullptr;
    }
    return sess.release();
}

TC_API int32_t tc_read_packet(
    void* handle,
    uint8_t* dst,
    int32_t dst_cap,
    tc_packet_info* info,
    int32_t timeout_ms
) {
    auto* sess = static_cast<CaptureSession*>(handle);
    if (!sess || !dst || dst_cap <= 0) return TC_READ_ERR;

    std::unique_lock<std::mutex> lk(sess->pktMu);
    if (sess->pktQueue.empty() && !sess->pktClosed) {
        if (timeout_ms < 0) {
            sess->pktCv.wait(lk, [&]() { return !sess->pktQueue.empty() || sess->pktClosed; });
        } else {
            sess->pktCv.wait_for(lk, std::chrono::milliseconds(timeout_ms), [&]() {
                return !sess->pktQueue.empty() || sess->pktClosed;
            });
        }
    }
    if (sess->pktQueue.empty()) {
        if (!sess->pktClosed) return TC_READ_TIMEOUT;
        return sess->workerError.load(std::memory_order_acquire) ? TC_READ_ERR : TC_READ_CLOSED;
    }

    auto& front = sess->pktQueue.front();
    if (info) *info = front.info;
    if (static_cast<int32_t>(front.data.size()) > dst_cap) {
        return TC_READ_TOO_BIG;
    }

    int32_t sz = static_cast<int32_t>(front.data.size());
    std::memcpy(dst, front.data.data(), sz);
    sess->pktQueue.pop_front();
    return sz;
}

TC_API int32_t tc_set_bitrate(void* handle, int32_t bitrate_kbps) {
    auto* sess = static_cast<CaptureSession*>(handle);
    if (!sess || bitrate_kbps < 200) return -1;
    sess->pendingBitrateKbps.store(bitrate_kbps, std::memory_order_release);
    sess->ctrlCv.notify_all();
    return 0;
}

TC_API int32_t tc_set_fps(void* handle, int32_t fps) {
    auto* sess = static_cast<CaptureSession*>(handle);
    if (!sess || fps <= 0) return -1;
    if (fps < 15) fps = 15;
    if (fps > 60) fps = 60;
    sess->pendingFps.store(fps, std::memory_order_release);
    sess->ctrlCv.notify_all();
    return 0;
}

TC_API int32_t tc_force_idr(void* handle) {
    auto* sess = static_cast<CaptureSession*>(handle);
    if (!sess) return -1;
    sess->forceIdrPending.store(true, std::memory_order_release);
    sess->ctrlCv.notify_all();
    return 0;
}

TC_API int32_t tc_get_info(void* handle, char* out_json, int32_t out_cap) {
    auto* sess = static_cast<CaptureSession*>(handle);
    if (!sess) return -1;
    std::ostringstream oss;
    oss << "{"
        << "\"codec\":\"" << codecName(sess->cfg.codec) << "\","
        << "\"encoder\":\"" << jsonEscape(sess->encoderName) << "\","
        << "\"hardware\":" << (sess->isHardwareMft ? "true" : "false") << ","
        << "\"asyncMft\":" << (sess->isAsyncMft ? "true" : "false") << ","
        << "\"width\":" << sess->outW << ","
        << "\"height\":" << sess->outH << ","
        << "\"fps\":" << sess->activeFps.load(std::memory_order_relaxed) << ","
        << "\"bitrateKbps\":" << sess->activeBitrateKbps.load(std::memory_order_relaxed) << ","
        << "\"framesSubmitted\":" << sess->framesSubmitted.load(std::memory_order_relaxed) << ","
        << "\"packetsEmitted\":" << sess->packetsEmitted.load(std::memory_order_relaxed) << ","
        << "\"keyframesEmitted\":" << sess->keyframesEmitted.load(std::memory_order_relaxed) << ","
        << "\"bitrateUpdates\":" << sess->bitrateUpdates.load(std::memory_order_relaxed) << ","
        << "\"forceIdrCalls\":" << sess->forceIdrCalls.load(std::memory_order_relaxed)
        << "}";
    std::string s = oss.str();
    if (out_json && out_cap > 0) {
        size_t n = std::min<size_t>(s.size(), static_cast<size_t>(out_cap - 1));
        std::memcpy(out_json, s.data(), n);
        out_json[n] = '\0';
        return static_cast<int32_t>(n);
    }
    return static_cast<int32_t>(s.size());
}

TC_API void tc_stop(void* handle) {
    auto* sess = static_cast<CaptureSession*>(handle);
    if (!sess) return;
    sess->stopping.store(true, std::memory_order_release);
    sess->ctrlCv.notify_all();
    if (sess->worker.joinable()) {
        sess->worker.join();
    }
    delete sess;
}

TC_API void* tc_opus_create(int32_t sample_rate, int32_t channels, int32_t bitrate_bps) {
    if (sample_rate <= 0) sample_rate = 48000;
    if (channels != 1 && channels != 2) channels = 2;
    if (bitrate_bps < 16000) bitrate_bps = 128000;
    int err = 0;
    OpusEncoder* enc = opus_encoder_create(sample_rate, channels, OPUS_APPLICATION_AUDIO, &err);
    if (!enc || err != OPUS_OK) {
        if (enc) opus_encoder_destroy(enc);
        return nullptr;
    }
    opus_encoder_ctl(enc, OPUS_SET_BITRATE(bitrate_bps));
    opus_encoder_ctl(enc, OPUS_SET_VBR(0));
    opus_encoder_ctl(enc, OPUS_SET_COMPLEXITY(5));
    opus_encoder_ctl(enc, OPUS_SET_INBAND_FEC(1));
    opus_encoder_ctl(enc, OPUS_SET_PACKET_LOSS_PERC(5));
    return enc;
}

TC_API int32_t tc_opus_encode_float(void* enc, const float* pcm, int32_t frame_size, uint8_t* out, int32_t max_bytes) {
    if (!enc || !pcm || !out || frame_size <= 0 || max_bytes <= 0) return -1;
    return static_cast<int32_t>(opus_encode_float(static_cast<OpusEncoder*>(enc), pcm, frame_size, out, max_bytes));
}

TC_API void tc_opus_destroy(void* enc) {
    if (enc) {
        opus_encoder_destroy(static_cast<OpusEncoder*>(enc));
    }
}

} // extern "C"
