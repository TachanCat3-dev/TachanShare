#pragma once

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

#ifdef TACHAN_CAPTURE_EXPORTS
#define TC_API __declspec(dllexport)
#else
#define TC_API __declspec(dllimport)
#endif

/* Video codec IDs */
#define TC_CODEC_H264 0
#define TC_CODEC_HEVC 1
#define TC_CODEC_AV1  2

/* Capture target types */
#define TC_TARGET_MONITOR 0
#define TC_TARGET_WINDOW  1

/* Packet flags */
#define TC_PKT_FLAG_KEYFRAME   (1u << 0)
#define TC_PKT_FLAG_HAS_CONFIG (1u << 1)

/* Return codes for tc_read_packet */
#define TC_READ_TIMEOUT  0
#define TC_READ_CLOSED  -1
#define TC_READ_ERR     -2
#define TC_READ_TOO_BIG -3

typedef struct tc_config {
    int32_t  target_type;    /* TC_TARGET_MONITOR (0) or TC_TARGET_WINDOW (1) */
    uint64_t target_handle;  /* HMONITOR or HWND (0 = primary monitor) */
    int32_t  width;          /* 0 = source width, else target output width (even) */
    int32_t  height;         /* 0 = source height, else target output height (even) */
    int32_t  fps;            /* target framerate (e.g. 60 or 30) */
    int32_t  bitrate_kbps;   /* target bitrate in kbps (e.g. 8000 = 8 Mbps) */
    int32_t  codec;          /* TC_CODEC_H264 / TC_CODEC_HEVC / TC_CODEC_AV1 */
    int32_t  gop_sec;        /* keyframe interval in seconds (0 = default 2) */
    int32_t  capture_cursor; /* 1 = capture mouse cursor, 0 = hide */
    int32_t  hide_border;    /* 1 = hide Win11 yellow WGC border, 0 = keep */
} tc_config;

typedef struct tc_packet_info {
    uint64_t pts_us;      /* monotonic presentation timestamp in microseconds */
    uint32_t size;        /* actual encoded packet size in bytes */
    uint32_t flags;       /* TC_PKT_FLAG_* bitmask */
    int32_t  width;       /* encoded video width */
    int32_t  height;      /* encoded video height */
    float    encode_ms;   /* input-to-output hardware encode latency in ms */
} tc_packet_info;

/* Probe available Media Foundation video encoders (hardware + software) as JSON.
   Returns bytes written (>= 0) or negative on error. */
TC_API int32_t tc_probe_encoders(char* out_json, int32_t out_cap);

/* Start a zero-copy WGC -> D3D11 NV12 -> Media Foundation MFT capture+encode session.
   Returns opaque handle on success, or NULL on failure (writes UTF-8 error to err_buf). */
TC_API void* tc_start(const tc_config* cfg, char* err_buf, int32_t err_cap);

/* Read next encoded packet (raw Annex-B for H.264/HEVC, raw OBU for AV1).
   Returns >0 (bytes copied into dst), 0 on timeout, or negative TC_READ_* code.
   If TC_READ_TOO_BIG, info->size holds the required buffer size and packet stays queued. */
TC_API int32_t tc_read_packet(
    void* handle,
    uint8_t* dst,
    int32_t dst_cap,
    tc_packet_info* info,
    int32_t timeout_ms
);

/* Update target bitrate live with 0ms interruption via ICodecAPI.
   Returns 0 on success, negative on error. */
TC_API int32_t tc_set_bitrate(void* handle, int32_t bitrate_kbps);

/* Update target encode/capture FPS live with 0ms interruption.
   Returns 0 on success, negative on error. */
TC_API int32_t tc_set_fps(void* handle, int32_t fps);

/* Request an immediate IDR keyframe on the very next encoded frame (for RTCP PLI).
   Returns 0 on success, negative on error. */
TC_API int32_t tc_force_idr(void* handle);

/* Query active session metadata (encoder name, hw/sw, dimensions, stats) as JSON.
   Returns bytes written (>= 0) or negative on error. */
TC_API int32_t tc_get_info(void* handle, char* out_json, int32_t out_cap);

/* Stop and release all D3D11 / WGC / MFT resources cleanly. */
TC_API void tc_stop(void* handle);

/* Embedded libopus real-time audio encoder (eliminates ffmpeg.exe for audio).
   Returns opaque OpusEncoder* or NULL on error. */
TC_API void*   tc_opus_create(int32_t sample_rate, int32_t channels, int32_t bitrate_bps);
TC_API int32_t tc_opus_encode_float(void* enc, const float* pcm, int32_t frame_size, uint8_t* out, int32_t max_bytes);
TC_API void    tc_opus_destroy(void* enc);

#ifdef __cplusplus
}
#endif
