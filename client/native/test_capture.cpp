#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <windows.h>

#include <chrono>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <string>
#include <vector>

#include "tachan_capture.h"

using Clock = std::chrono::steady_clock;

static double elapsedMs(Clock::time_point t0) {
    return std::chrono::duration<double, std::milli>(Clock::now() - t0).count();
}

static bool runCodecBenchmark(int32_t codec, const char* label, int32_t targetType, uint64_t handleVal) {
    std::printf("\n============================================================\n");
    std::printf("Testing [%s] target=%s\n", label, targetType == TC_TARGET_WINDOW ? "WINDOW" : "MONITOR");

    tc_config cfg{};
    cfg.target_type = targetType;
    cfg.target_handle = handleVal;
    cfg.width = 1920;
    cfg.height = 1080;
    cfg.fps = 60;
    cfg.bitrate_kbps = 12000; // Start at 12 Mbps
    cfg.codec = codec;
    cfg.gop_sec = 4; // 4s GOP so mid-stream ForceIDR is unmistakably on-demand!
    cfg.capture_cursor = 1;
    cfg.hide_border = 1;

    char err[512]{};
    auto tStart = Clock::now();
    void* h = tc_start(&cfg, err, sizeof(err));
    if (!h) {
        std::printf("  [FAIL] tc_start failed: %s\n", err);
        return false;
    }

    char infoJson[1024]{};
    tc_get_info(h, infoJson, sizeof(infoJson));
    std::printf("  Started in %.1f ms | %s\n", elapsedMs(tStart), infoJson);

    std::vector<uint8_t> buf(4 * 1024 * 1024);

    // Phase 1: 2.0s @ 12 Mbps
    auto p1Start = Clock::now();
    int p1Pkts = 0, p1Keys = 0;
    uint64_t p1Bytes = 0;
    double p1EncMsSum = 0.0;
    double maxGapMs = 0.0;
    auto lastPkt = Clock::now();
    while (elapsedMs(p1Start) < 2000.0) {
        tc_packet_info pi{};
        int32_t n = tc_read_packet(h, buf.data(), static_cast<int32_t>(buf.size()), &pi, 200);
        if (n > 0) {
            if (p1Pkts > 0) {
                double g = elapsedMs(lastPkt);
                if (g > maxGapMs) maxGapMs = g;
            }
            lastPkt = Clock::now();
            p1Pkts++;
            p1Bytes += static_cast<uint64_t>(n);
            p1EncMsSum += pi.encode_ms;
            if (pi.flags & TC_PKT_FLAG_KEYFRAME) p1Keys++;
        } else if (n < 0) {
            std::printf("  [FAIL] read error %d\n", n);
            tc_stop(h);
            return false;
        }
    }
    double p1Sec = elapsedMs(p1Start) / 1000.0;
    double p1Fps = p1Pkts / p1Sec;
    double p1Mbps = (p1Bytes * 8.0) / (p1Sec * 1e6);
    double p1AvgEnc = p1Pkts > 0 ? p1EncMsSum / p1Pkts : 0.0;
    std::printf("  Phase 1 (12 Mbps target): %.1f fps | %.2f Mbps | pkts=%d keys=%d | avgEnc=%.2f ms | maxGap=%.1f ms\n",
                p1Fps, p1Mbps, p1Pkts, p1Keys, p1AvgEnc, maxGapMs);

    // Phase 2: Live 0ms SetBitrate -> 3.5 Mbps + ForceIDR latency test
    auto tReconf = Clock::now();
    tc_set_bitrate(h, 3500);
    tc_force_idr(h);
    double idrLatencyMs = -1.0;
    int idrFramesAway = -1;
    bool idrHasConfig = false;

    auto p2Start = Clock::now();
    int p2Pkts = 0, p2Keys = 0;
    uint64_t p2Bytes = 0;
    double p2MaxGap = 0.0;
    lastPkt = Clock::now();
    while (elapsedMs(p2Start) < 2200.0) {
        tc_packet_info pi{};
        int32_t n = tc_read_packet(h, buf.data(), static_cast<int32_t>(buf.size()), &pi, 200);
        if (n > 0) {
            double g = elapsedMs(lastPkt);
            if (g > p2MaxGap) p2MaxGap = g;
            lastPkt = Clock::now();
            p2Pkts++;
            if (idrLatencyMs < 0 && (pi.flags & TC_PKT_FLAG_KEYFRAME)) {
                idrLatencyMs = elapsedMs(tReconf);
                idrFramesAway = p2Pkts;
                idrHasConfig = (pi.flags & TC_PKT_FLAG_HAS_CONFIG) != 0;
            }
            // Measure steady bitrate after initial 400ms transition
            if (elapsedMs(p2Start) >= 400.0) {
                p2Bytes += static_cast<uint64_t>(n);
            }
            if (pi.flags & TC_PKT_FLAG_KEYFRAME) p2Keys++;
        } else if (n < 0) {
            std::printf("  [FAIL] phase 2 read error %d\n", n);
            tc_stop(h);
            return false;
        }
    }
    double p2Sec = elapsedMs(p2Start) / 1000.0;
    double p2SteadySec = std::max(0.1, p2Sec - 0.4);
    double p2Fps = p2Pkts / p2Sec;
    double p2Mbps = (p2Bytes * 8.0) / (p2SteadySec * 1e6);
    std::printf("  Phase 2 (3.5 Mbps live):  %.1f fps | %.2f Mbps | pkts=%d keys=%d | maxGap=%.1f ms (0ms restart!)\n",
                p2Fps, p2Mbps, p2Pkts, p2Keys, p2MaxGap);
    std::printf("  ForceIDR response:        %.1f ms (frame #%d after call, hasConfig=%s)\n",
                idrLatencyMs, idrFramesAway, idrHasConfig ? "true" : "false");

    tc_get_info(h, infoJson, sizeof(infoJson));
    std::printf("  Final stats: %s\n", infoJson);

    auto tStop = Clock::now();
    tc_stop(h);
    std::printf("  Stopped cleanly in %.1f ms\n", elapsedMs(tStop));
    return p1Pkts >= 60 && p2Pkts >= 60;
}

static HWND findAnyVisibleWindow() {
    struct Ctx { HWND found = nullptr; };
    Ctx ctx;
    EnumWindows([](HWND hwnd, LPARAM lp) -> BOOL {
        auto* c = reinterpret_cast<Ctx*>(lp);
        if (!IsWindowVisible(hwnd) || IsIconic(hwnd)) return TRUE;
        RECT r{};
        if (!GetWindowRect(hwnd, &r)) return TRUE;
        int w = r.right - r.left;
        int h = r.bottom - r.top;
        if (w < 400 || h < 300) return TRUE;
        wchar_t title[128]{};
        if (GetWindowTextW(hwnd, title, 128) <= 0) return TRUE;
        c->found = hwnd;
        return FALSE;
    }, reinterpret_cast<LPARAM>(&ctx));
    return ctx.found;
}

int main() {
    setvbuf(stdout, nullptr, _IONBF, 0);
    setvbuf(stderr, nullptr, _IONBF, 0);
    SetProcessDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2);

    char probe[8192]{};
    tc_probe_encoders(probe, sizeof(probe));
    std::printf("Probed Media Foundation Encoders:\n%s\n", probe);

    // Quick embedded libopus test (48kHz stereo, 20ms = 960 frames, 128 kbps)
    {
        void* oenc = tc_opus_create(48000, 2, 128000);
        if (!oenc) {
            std::printf("[FAIL] tc_opus_create failed\n");
            return 1;
        }
        std::vector<float> pcm(960 * 2, 0.0f);
        for (int i = 0; i < 960; ++i) {
            float s = 0.25f * static_cast<float>(sin(2.0 * 3.14159265 * 440.0 * i / 48000.0));
            pcm[i * 2] = s;
            pcm[i * 2 + 1] = s;
        }
        uint8_t out[4000]{};
        int32_t nb = tc_opus_encode_float(oenc, pcm.data(), 960, out, sizeof(out));
        tc_opus_destroy(oenc);
        std::printf("Embedded libopus test: 960f stereo 48kHz -> %d bytes (expected ~320 B)\n", nb);
        if (nb <= 10) return 1;
    }

    runCodecBenchmark(TC_CODEC_H264, "H.264", TC_TARGET_MONITOR, 0);
    runCodecBenchmark(TC_CODEC_HEVC, "HEVC (H.265)", TC_TARGET_MONITOR, 0);
    runCodecBenchmark(TC_CODEC_AV1,  "AV1", TC_TARGET_MONITOR, 0);

    HWND win = findAnyVisibleWindow();
    if (win) {
        wchar_t title[128]{};
        GetWindowTextW(win, title, 128);
        std::printf("\nFound visible window HWND=0x%llX for single-window WGC test\n",
                    static_cast<unsigned long long>(reinterpret_cast<uintptr_t>(win)));
        runCodecBenchmark(TC_CODEC_H264, "H.264 Single-Window", TC_TARGET_WINDOW,
                          static_cast<uint64_t>(reinterpret_cast<uintptr_t>(win)));
    }
    return 0;
}
