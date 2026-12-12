/*
 * Set accurate H.264/H.265 SPS VUI color signaling for captured HDMI frames.
 *
 * libkvm.so configures Axera VENC channels via AX_VENC_CreateChnEx and updates
 * resolution via AX_VENC_SetChnAttr without calling AX_VENC_SetVuiParam. Inside
 * libax_venc.so, VCEncInit hardcodes video_full_range_flag=1 (Full Range 0-255)
 * and BT.470BG/BT.601 colorimetry, and H26xSetChnAttr recreates VCEncInst and
 * resets any prior VUI configuration.
 *
 * Because the LT6911 -> VIN bypass path delivers Limited-Range (16-235) NV12
 * frames, declaring full range in the SPS prevents browsers from expanding
 * 16-235 to 0-255, leaving black elevated at ~16 and white dimmed at ~235.
 *
 * Preloading this library into NanoKVM-Server applies AX_VENC_SetVuiParam right
 * after channel creation and resolution changes for H.264/H.265 channels (with
 * Limited Range by default, or Full Range if KVM_VENC_FULL_RANGE=1), while
 * leaving JPEG/MJPEG channels untouched.
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <syslog.h>

/* From the AX620E/AX630C SDK (ax_base_type.h, ax_global_type.h, ax_venc_comm.h). */
typedef unsigned char AX_U8;
typedef unsigned short AX_U16;
typedef unsigned int AX_U32;
typedef int AX_S32;
typedef AX_S32 VENC_CHN;

enum {
    PT_JPEG  = 26,
    PT_H264  = 96,
    PT_H265  = 265,
    PT_MJPEG = 1002
};

typedef struct {
    AX_S32 enType;
    AX_U32 u32MaxPicWidth;
    AX_U32 u32MaxPicHeight;
    AX_S32 enMemSource;
    AX_U32 u32BufSize;
    AX_S32 enProfile;
    AX_S32 enLevel;
    AX_S32 enTier;
    AX_U32 u32PicWidthSrc;
    AX_U32 u32PicHeightSrc;
} AX_VENC_CHN_ATTR_HEAD_T;

typedef struct {
    AX_U8  aspect_ratio_info_present_flag;
    AX_U8  aspect_ratio_idc;
    AX_U8  overscan_info_present_flag;
    AX_U8  overscan_appropriate_flag;
    AX_U16 sar_width;
    AX_U16 sar_height;
} AX_VENC_VUI_ASPECT_RATIO_T;

typedef struct {
    AX_U8  timing_info_present_flag;
    AX_U32 num_units_in_tick;
    AX_U32 time_scale;
    AX_U8  fixed_frame_rate_flag;
    AX_U32 num_ticks_poc_diff_one_minus1;
} AX_VENC_VUI_TIME_INFO_T;

typedef struct {
    AX_U8 video_signal_type_present_flag;
    AX_U8 video_format;
    AX_U8 video_full_range_flag;
    AX_U8 colour_description_present_flag;
    AX_U8 colour_primaries;
    AX_U8 transfer_characteristics;
    AX_U8 matrix_coefficients;
} AX_VENC_VUI_VIDEO_SIGNAL_T;

typedef struct {
    AX_U8 bitstream_restriction_flag;
} AX_VENC_VUI_BITSTREAM_RESTRIC_T;

typedef struct {
    AX_VENC_VUI_ASPECT_RATIO_T      stVuiAspectRatio;
    AX_VENC_VUI_TIME_INFO_T         stVuiTimeInfo;
    AX_VENC_VUI_VIDEO_SIGNAL_T      stVuiVideoSignal;
    AX_VENC_VUI_BITSTREAM_RESTRIC_T stVuiBitstreamRestric;
} AX_VENC_VUI_PARAM_T;

/* Verify ABI layout against shipped libax_venc.so expectations. */
_Static_assert(offsetof(AX_VENC_CHN_ATTR_HEAD_T, enType) == 0, "enType offset");
_Static_assert(offsetof(AX_VENC_CHN_ATTR_HEAD_T, u32MaxPicWidth) == 4, "maxW offset");
_Static_assert(offsetof(AX_VENC_CHN_ATTR_HEAD_T, u32MaxPicHeight) == 8, "maxH offset");
_Static_assert(offsetof(AX_VENC_CHN_ATTR_HEAD_T, u32PicWidthSrc) == 32, "picW offset");
_Static_assert(offsetof(AX_VENC_CHN_ATTR_HEAD_T, u32PicHeightSrc) == 36, "picH offset");

_Static_assert(sizeof(AX_VENC_VUI_PARAM_T) == 36, "VUI param size");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.video_signal_type_present_flag) == 28, "signal_present offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.video_format) == 29, "video_format offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.video_full_range_flag) == 30, "full_range offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.colour_description_present_flag) == 31, "colour_desc offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.colour_primaries) == 32, "primaries offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.transfer_characteristics) == 33, "transfer offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiVideoSignal.matrix_coefficients) == 34, "matrix offset");
_Static_assert(offsetof(AX_VENC_VUI_PARAM_T, stVuiBitstreamRestric.bitstream_restriction_flag) == 35, "bsr offset");

typedef AX_S32 (*create_chn_ex_fn)(VENC_CHN *, const void *);
typedef AX_S32 (*create_chn_fn)(VENC_CHN, const void *);
typedef AX_S32 (*set_chn_attr_fn)(VENC_CHN, const void *);
typedef AX_S32 (*set_vui_param_fn)(VENC_CHN, const AX_VENC_VUI_PARAM_T *);

static create_chn_ex_fn real_create_chn_ex;
static create_chn_fn real_create_chn;
static set_chn_attr_fn real_set_chn_attr;
static set_vui_param_fn real_set_vui_param;

static AX_U8 full_range;

static void resolve_symbols(void)
{
    if (!real_create_chn_ex)
        real_create_chn_ex = (create_chn_ex_fn)dlsym(RTLD_NEXT, "AX_VENC_CreateChnEx");
    if (!real_create_chn)
        real_create_chn = (create_chn_fn)dlsym(RTLD_NEXT, "AX_VENC_CreateChn");
    if (!real_set_chn_attr)
        real_set_chn_attr = (set_chn_attr_fn)dlsym(RTLD_NEXT, "AX_VENC_SetChnAttr");
    if (!real_set_vui_param) {
        real_set_vui_param = (set_vui_param_fn)dlsym(RTLD_NEXT, "AX_VENC_SetVuiParam");
        if (!real_set_vui_param)
            real_set_vui_param = (set_vui_param_fn)dlsym(RTLD_DEFAULT, "AX_VENC_SetVuiParam");
    }
}

static void apply_vui(VENC_CHN chn, const AX_VENC_CHN_ATTR_HEAD_T *attr)
{
    if (!attr || (attr->enType != PT_H264 && attr->enType != PT_H265))
        return;

    resolve_symbols();
    if (!real_set_vui_param) {
        syslog(LOG_WARNING, "AX_VENC_SetVuiParam symbol unavailable; chn=%d left at VENC defaults", chn);
        return;
    }

    AX_U32 w = attr->u32PicWidthSrc ? attr->u32PicWidthSrc : attr->u32MaxPicWidth;
    AX_U32 h = attr->u32PicHeightSrc ? attr->u32PicHeightSrc : attr->u32MaxPicHeight;

    AX_VENC_VUI_PARAM_T vui;
    memset(&vui, 0, sizeof vui);
    vui.stVuiVideoSignal.video_signal_type_present_flag = 1;
    vui.stVuiVideoSignal.video_format = 5; /* Unspecified: valid in both H.264 [0..7] and H.265 [0..5] */
    vui.stVuiVideoSignal.video_full_range_flag = full_range;
    vui.stVuiVideoSignal.colour_description_present_flag = 1;

    if (w >= 1280 || h >= 720) {
        /* BT.709 for HD / 2K / 4K / Ultrawide */
        vui.stVuiVideoSignal.colour_primaries = 1;
        vui.stVuiVideoSignal.transfer_characteristics = 1;
        vui.stVuiVideoSignal.matrix_coefficients = 1;
    } else {
        /* SMPTE 170M / BT.601 for SD */
        vui.stVuiVideoSignal.colour_primaries = 6;
        vui.stVuiVideoSignal.transfer_characteristics = 1;
        vui.stVuiVideoSignal.matrix_coefficients = 6;
    }

    AX_S32 rc = real_set_vui_param(chn, &vui);
    if (rc != 0) {
        syslog(LOG_WARNING, "AX_VENC_SetVuiParam(chn=%d) failed: 0x%X", chn, (unsigned)rc);
    } else {
        syslog(LOG_INFO, "chn=%d type=%d %ux%u VUI: range=%u prim=%u xfer=%u mat=%u",
               chn, attr->enType, w, h,
               vui.stVuiVideoSignal.video_full_range_flag,
               vui.stVuiVideoSignal.colour_primaries,
               vui.stVuiVideoSignal.transfer_characteristics,
               vui.stVuiVideoSignal.matrix_coefficients);
    }
}

AX_S32 AX_VENC_CreateChnEx(VENC_CHN *pVeChn, const void *pstAttr)
{
    resolve_symbols();
    if (!real_create_chn_ex)
        return -1;

    AX_S32 ret = real_create_chn_ex(pVeChn, pstAttr);
    if (ret == 0 && pVeChn)
        apply_vui(*pVeChn, (const AX_VENC_CHN_ATTR_HEAD_T *)pstAttr);
    return ret;
}

AX_S32 AX_VENC_CreateChn(VENC_CHN VeChn, const void *pstAttr)
{
    resolve_symbols();
    if (!real_create_chn)
        return -1;

    AX_S32 ret = real_create_chn(VeChn, pstAttr);
    if (ret == 0)
        apply_vui(VeChn, (const AX_VENC_CHN_ATTR_HEAD_T *)pstAttr);
    return ret;
}

AX_S32 AX_VENC_SetChnAttr(VENC_CHN VeChn, const void *pstChnAttr)
{
    resolve_symbols();
    if (!real_set_chn_attr)
        return -1;

    AX_S32 ret = real_set_chn_attr(VeChn, pstChnAttr);
    if (ret == 0)
        apply_vui(VeChn, (const AX_VENC_CHN_ATTR_HEAD_T *)pstChnAttr);
    return ret;
}

__attribute__((constructor)) static void init(void)
{
    const char *env = getenv("KVM_VENC_FULL_RANGE");
    full_range = (env && strcmp(env, "1") == 0) ? 1 : 0;

    /* Child processes spawned by NanoKVM-Server must not inherit LD_PRELOAD. */
    unsetenv("LD_PRELOAD");
    unsetenv("KVM_VENC_FULL_RANGE");

    openlog("venc-vui", LOG_PID, LOG_DAEMON);
    resolve_symbols();
    syslog(LOG_INFO, "active: video_full_range_flag=%u (%s)",
           full_range, full_range ? "full" : "limited");
}
