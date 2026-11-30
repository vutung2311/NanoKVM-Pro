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
 * Captured HDMI desktop content also uses the sRGB transfer curve (matching
 * our Gamma 2.20 EDIDs), so transfer_characteristics=13 (IEC 61966-2-1 / sRGB)
 * avoids BT.709-vs-sRGB brightness shifts across browser overlay/compositor
 * transitions while preserving BT.709/BT.601 primaries and YUV matrix.
 *
 * Preloading this library into NanoKVM-Server applies AX_VENC_SetVuiParam right
 * after channel creation and attribute updates and before StartRecvFrame, and
 * treats redundant AX_VENC_ResetChn calls on an already-RESET channel as a no-op
 * so us_ax_set_resolution still reconfigures inactive channels and re-applies VUI.
 */
#define _GNU_SOURCE
#include <dlfcn.h>
#include <pthread.h>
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

#define MAX_VENC_CHN 16
#define AX_ERR_VENC_NOT_PERM ((AX_S32)0x80070215)

enum chn_state {
    CHN_NONE = 0,
    CHN_CREATED,
    CHN_RUNNING,
    CHN_STOPPED,
    CHN_RESET
};

struct chn_record {
    enum chn_state state;
    AX_S32 enType;
    AX_U32 width;
    AX_U32 height;
};

typedef AX_S32 (*create_chn_ex_fn)(VENC_CHN *, const void *);
typedef AX_S32 (*create_chn_fn)(VENC_CHN, const void *);
typedef AX_S32 (*set_chn_attr_fn)(VENC_CHN, const void *);
typedef AX_S32 (*start_recv_frame_fn)(VENC_CHN, const void *);
typedef AX_S32 (*stop_recv_frame_fn)(VENC_CHN);
typedef AX_S32 (*reset_chn_fn)(VENC_CHN);
typedef AX_S32 (*destroy_chn_fn)(VENC_CHN);
typedef AX_S32 (*get_chn_attr_fn)(VENC_CHN, void *);
typedef AX_S32 (*set_vui_param_fn)(VENC_CHN, const AX_VENC_VUI_PARAM_T *);

struct venc_syms {
    create_chn_ex_fn create_chn_ex;
    create_chn_fn create_chn;
    set_chn_attr_fn set_chn_attr;
    start_recv_frame_fn start_recv_frame;
    stop_recv_frame_fn stop_recv_frame;
    reset_chn_fn reset_chn;
    destroy_chn_fn destroy_chn;
    get_chn_attr_fn get_chn_attr;
    set_vui_param_fn set_vui_param;
};

static pthread_mutex_t sym_mu = PTHREAD_MUTEX_INITIALIZER;
static struct venc_syms real_syms;

static pthread_mutex_t chn_mu = PTHREAD_MUTEX_INITIALIZER;
static struct chn_record chn_records[MAX_VENC_CHN];

static AX_U8 full_range;

static void resolve_symbols(struct venc_syms *out)
{
    pthread_mutex_lock(&sym_mu);
    if (!real_syms.create_chn_ex)
        real_syms.create_chn_ex = (create_chn_ex_fn)dlsym(RTLD_NEXT, "AX_VENC_CreateChnEx");
    if (!real_syms.create_chn)
        real_syms.create_chn = (create_chn_fn)dlsym(RTLD_NEXT, "AX_VENC_CreateChn");
    if (!real_syms.set_chn_attr)
        real_syms.set_chn_attr = (set_chn_attr_fn)dlsym(RTLD_NEXT, "AX_VENC_SetChnAttr");
    if (!real_syms.start_recv_frame)
        real_syms.start_recv_frame = (start_recv_frame_fn)dlsym(RTLD_NEXT, "AX_VENC_StartRecvFrame");
    if (!real_syms.stop_recv_frame)
        real_syms.stop_recv_frame = (stop_recv_frame_fn)dlsym(RTLD_NEXT, "AX_VENC_StopRecvFrame");
    if (!real_syms.reset_chn)
        real_syms.reset_chn = (reset_chn_fn)dlsym(RTLD_NEXT, "AX_VENC_ResetChn");
    if (!real_syms.destroy_chn)
        real_syms.destroy_chn = (destroy_chn_fn)dlsym(RTLD_NEXT, "AX_VENC_DestroyChn");
    if (!real_syms.get_chn_attr) {
        real_syms.get_chn_attr = (get_chn_attr_fn)dlsym(RTLD_NEXT, "AX_VENC_GetChnAttr");
        if (!real_syms.get_chn_attr)
            real_syms.get_chn_attr = (get_chn_attr_fn)dlsym(RTLD_DEFAULT, "AX_VENC_GetChnAttr");
    }
    if (!real_syms.set_vui_param) {
        real_syms.set_vui_param = (set_vui_param_fn)dlsym(RTLD_NEXT, "AX_VENC_SetVuiParam");
        if (!real_syms.set_vui_param)
            real_syms.set_vui_param = (set_vui_param_fn)dlsym(RTLD_DEFAULT, "AX_VENC_SetVuiParam");
    }
    if (out)
        *out = real_syms;
    pthread_mutex_unlock(&sym_mu);
}

static void extract_attr_dims(const AX_VENC_CHN_ATTR_HEAD_T *attr,
                              AX_S32 *enType, AX_U32 *w, AX_U32 *h)
{
    *enType = attr->enType;
    *w = attr->u32PicWidthSrc ? attr->u32PicWidthSrc : attr->u32MaxPicWidth;
    *h = attr->u32PicHeightSrc ? attr->u32PicHeightSrc : attr->u32MaxPicHeight;
}

static void apply_vui_dims(VENC_CHN chn, AX_S32 enType, AX_U32 w, AX_U32 h,
                           set_vui_param_fn set_vui_param)
{
    if (enType != PT_H264 && enType != PT_H265)
        return;

    if (!set_vui_param) {
        syslog(LOG_WARNING, "AX_VENC_SetVuiParam symbol unavailable; chn=%d left at VENC defaults", chn);
        return;
    }

    AX_VENC_VUI_PARAM_T vui;
    memset(&vui, 0, sizeof vui);
    vui.stVuiVideoSignal.video_signal_type_present_flag = 1;
    vui.stVuiVideoSignal.video_format = 5; /* Unspecified: valid in both H.264 [0..7] and H.265 [0..5] */
    vui.stVuiVideoSignal.video_full_range_flag = full_range;
    vui.stVuiVideoSignal.colour_description_present_flag = 1;

    if (w >= 1280 || h >= 720 || (w == 0 && h == 0)) {
        /* BT.709 primaries/matrix with IEC 61966-2-1 sRGB transfer for HD+ / unknown initial dims */
        vui.stVuiVideoSignal.colour_primaries = 1;
        vui.stVuiVideoSignal.transfer_characteristics = 13;
        vui.stVuiVideoSignal.matrix_coefficients = 1;
    } else {
        /* SMPTE 170M / BT.601 primaries/matrix with IEC 61966-2-1 sRGB transfer for SD */
        vui.stVuiVideoSignal.colour_primaries = 6;
        vui.stVuiVideoSignal.transfer_characteristics = 13;
        vui.stVuiVideoSignal.matrix_coefficients = 6;
    }

    AX_S32 rc = set_vui_param(chn, &vui);
    if (rc != 0) {
        syslog(LOG_WARNING, "AX_VENC_SetVuiParam(chn=%d) failed: 0x%X", chn, (unsigned)rc);
    } else {
        syslog(LOG_INFO, "chn=%d type=%d %ux%u VUI: range=%u prim=%u xfer=%u mat=%u",
               chn, enType, w, h,
               vui.stVuiVideoSignal.video_full_range_flag,
               vui.stVuiVideoSignal.colour_primaries,
               vui.stVuiVideoSignal.transfer_characteristics,
               vui.stVuiVideoSignal.matrix_coefficients);
    }
}

static void record_chn_and_apply_vui(VENC_CHN chn, const void *pstAttr,
                                     int set_created, set_vui_param_fn set_vui_param)
{
    const AX_VENC_CHN_ATTR_HEAD_T *attr = (const AX_VENC_CHN_ATTR_HEAD_T *)pstAttr;
    if (!attr)
        return;

    AX_S32 enType = 0;
    AX_U32 w = 0;
    AX_U32 h = 0;
    extract_attr_dims(attr, &enType, &w, &h);

    if (chn >= 0 && chn < MAX_VENC_CHN) {
        pthread_mutex_lock(&chn_mu);
        if (set_created)
            chn_records[chn].state = CHN_CREATED;
        chn_records[chn].enType = enType;
        chn_records[chn].width = w;
        chn_records[chn].height = h;
        pthread_mutex_unlock(&chn_mu);
    }

    apply_vui_dims(chn, enType, w, h, set_vui_param);
}

AX_S32 AX_VENC_CreateChnEx(VENC_CHN *pVeChn, const void *pstAttr)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.create_chn_ex)
        return -1;

    AX_S32 ret = syms.create_chn_ex(pVeChn, pstAttr);
    if (ret == 0 && pVeChn)
        record_chn_and_apply_vui(*pVeChn, pstAttr, 1, syms.set_vui_param);
    return ret;
}

AX_S32 AX_VENC_CreateChn(VENC_CHN VeChn, const void *pstAttr)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.create_chn)
        return -1;

    AX_S32 ret = syms.create_chn(VeChn, pstAttr);
    if (ret == 0)
        record_chn_and_apply_vui(VeChn, pstAttr, 1, syms.set_vui_param);
    return ret;
}

AX_S32 AX_VENC_SetChnAttr(VENC_CHN VeChn, const void *pstChnAttr)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.set_chn_attr)
        return -1;

    AX_S32 ret = syms.set_chn_attr(VeChn, pstChnAttr);
    if (ret == 0)
        record_chn_and_apply_vui(VeChn, pstChnAttr, 0, syms.set_vui_param);
    return ret;
}

AX_S32 AX_VENC_StartRecvFrame(VENC_CHN VeChn, const void *pstRecvParam)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.start_recv_frame)
        return -1;

    enum chn_state state = CHN_NONE;
    AX_S32 enType = 0;
    AX_U32 w = 0;
    AX_U32 h = 0;
    if (VeChn >= 0 && VeChn < MAX_VENC_CHN) {
        pthread_mutex_lock(&chn_mu);
        state = chn_records[VeChn].state;
        enType = chn_records[VeChn].enType;
        w = chn_records[VeChn].width;
        h = chn_records[VeChn].height;
        pthread_mutex_unlock(&chn_mu);
    }

    int fetched_attr = 0;
    if (state == CHN_NONE && syms.get_chn_attr) {
        union {
            AX_VENC_CHN_ATTR_HEAD_T head;
            unsigned char raw[256];
        } attr_buf;
        memset(&attr_buf, 0, sizeof attr_buf);
        if (syms.get_chn_attr(VeChn, attr_buf.raw) == 0) {
            extract_attr_dims(&attr_buf.head, &enType, &w, &h);
            fetched_attr = 1;
        }
    }

    if (enType == PT_H264 || enType == PT_H265)
        apply_vui_dims(VeChn, enType, w, h, syms.set_vui_param);

    AX_S32 ret = syms.start_recv_frame(VeChn, pstRecvParam);
    if (ret == 0 && VeChn >= 0 && VeChn < MAX_VENC_CHN) {
        pthread_mutex_lock(&chn_mu);
        chn_records[VeChn].state = CHN_RUNNING;
        if (fetched_attr && chn_records[VeChn].enType == 0) {
            chn_records[VeChn].enType = enType;
            chn_records[VeChn].width = w;
            chn_records[VeChn].height = h;
        }
        pthread_mutex_unlock(&chn_mu);
    }
    return ret;
}

AX_S32 AX_VENC_StopRecvFrame(VENC_CHN VeChn)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.stop_recv_frame)
        return -1;

    AX_S32 ret = syms.stop_recv_frame(VeChn);
    if (ret == 0 && VeChn >= 0 && VeChn < MAX_VENC_CHN) {
        pthread_mutex_lock(&chn_mu);
        chn_records[VeChn].state = CHN_STOPPED;
        pthread_mutex_unlock(&chn_mu);
    }
    return ret;
}

AX_S32 AX_VENC_ResetChn(VENC_CHN VeChn)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.reset_chn)
        return -1;

    AX_S32 ret = syms.reset_chn(VeChn);
    if (ret == 0) {
        if (VeChn >= 0 && VeChn < MAX_VENC_CHN) {
            pthread_mutex_lock(&chn_mu);
            chn_records[VeChn].state = CHN_RESET;
            pthread_mutex_unlock(&chn_mu);
        }
        return 0;
    }

    if (ret == AX_ERR_VENC_NOT_PERM && VeChn >= 0 && VeChn < MAX_VENC_CHN) {
        pthread_mutex_lock(&chn_mu);
        enum chn_state st = chn_records[VeChn].state;
        pthread_mutex_unlock(&chn_mu);
        if (st == CHN_RESET) {
            syslog(LOG_INFO, "chn=%d already in RESET state; allowing ResetChn no-op", VeChn);
            return 0;
        }
    }
    return ret;
}

AX_S32 AX_VENC_DestroyChn(VENC_CHN VeChn)
{
    struct venc_syms syms;
    resolve_symbols(&syms);
    if (!syms.destroy_chn)
        return -1;

    AX_S32 ret = syms.destroy_chn(VeChn);
    if (ret == 0 && VeChn >= 0 && VeChn < MAX_VENC_CHN) {
        pthread_mutex_lock(&chn_mu);
        memset(&chn_records[VeChn], 0, sizeof chn_records[VeChn]);
        pthread_mutex_unlock(&chn_mu);
    }
    return ret;
}

__attribute__((constructor)) static void init(void)
{
    const char *env = getenv("KVM_VENC_FULL_RANGE");
    full_range = (env && strcmp(env, "1") == 0) ? 1 : 0;

    /* Child processes spawned by NanoKVM-Server must not inherit LD_PRELOAD. */
    unsetenv("LD_PRELOAD");

    openlog("venc-vui", LOG_PID, LOG_DAEMON);
    resolve_symbols(NULL);
    syslog(LOG_INFO, "active: video_full_range_flag=%u (%s)",
           full_range, full_range ? "full" : "limited");
}
