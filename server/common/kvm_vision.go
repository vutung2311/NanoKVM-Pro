//go:build arm64 && cgo

package common

/*
	#cgo CFLAGS: -I../include
	#cgo LDFLAGS: -L../dl_lib -lkvm -ldl
	#define _GNU_SOURCE
	#include <dlfcn.h>
	#include <pthread.h>
	#include <signal.h>
	#include <stdint.h>
	#include <string.h>
	#include "kvm_vision.h"

	// libkvm starts its encoder threads (VencTask-0, H26xProcThread,
	// JencProcThread) from inside these calls, and they wait in the VENC
	// driver's interruptible sleep. A signal landing in that sleep (the Go
	// CPU profiler's SIGPROF reproduces it within seconds; any process-wide
	// signal can do it) leaves the encoder rejecting every frame until the
	// device reboots. Every call runs with signals blocked, so the threads it
	// creates inherit that mask and its own waits are not interrupted.
	// Faults stay unblocked so a crash in the library still reports.
	static void kvmv_block_signals(sigset_t *old)
	{
		sigset_t all;
		sigfillset(&all);
		sigdelset(&all, SIGSEGV);
		sigdelset(&all, SIGBUS);
		sigdelset(&all, SIGFPE);
		sigdelset(&all, SIGILL);
		sigdelset(&all, SIGTRAP);
		pthread_sigmask(SIG_BLOCK, &all, old);
	}

	#define KVMV_NOSIG(call) ({ \
		sigset_t _old; \
		kvmv_block_signals(&_old); \
		__typeof__(call) _r = (call); \
		pthread_sigmask(SIG_SETMASK, &_old, NULL); \
		_r; \
	})

	static void nosig_kvmv_init(uint8_t debug)
	{
		sigset_t old;
		kvmv_block_signals(&old);
		kvmv_init(debug);
		pthread_sigmask(SIG_SETMASK, &old, NULL);
	}

	static void nosig_kvmv_deinit(void)
	{
		sigset_t old;
		kvmv_block_signals(&old);
		kvmv_deinit();
		pthread_sigmask(SIG_SETMASK, &old, NULL);
	}

	static int nosig_kvmv_read_img(uint16_t w, uint16_t h, uint8_t type, uint16_t param,
		uint8_t **data, uint32_t *size)
	{
		return KVMV_NOSIG(kvmv_read_img(w, h, type, param, data, size));
	}
	static int nosig_kvmv_read_audio(uint8_t **data, uint32_t *size)
	{
		return KVMV_NOSIG(kvmv_read_audio(data, size));
	}
	static int nosig_kvmv_set_rate_control(uint8_t mode) { return KVMV_NOSIG(kvmv_set_rate_control(mode)); }
	static int nosig_kvmv_set_fps(uint8_t fps) { return KVMV_NOSIG(kvmv_set_fps(fps)); }
	static int nosig_kvmv_get_fps(void) { return KVMV_NOSIG(kvmv_get_fps()); }
	static int nosig_kvmv_set_gop(uint8_t gop) { return KVMV_NOSIG(kvmv_set_gop(gop)); }
	static int nosig_kvmv_hdmi_control(uint8_t en) { return KVMV_NOSIG(kvmv_hdmi_control(en)); }

	static pthread_mutex_t venc_sym_mu = PTHREAD_MUTEX_INITIALIZER;
	struct venc_syms_t {
		int (*get_attr)(int32_t, void *);
		int (*req_idr)(int32_t, int);
		int (*set_res)(int, int, int);
		int (*enable_stream)(int);
		int (*set_fps)(void *, int, uint32_t, uint32_t);
	};
	static struct venc_syms_t cached_venc_syms;

	static void resolve_venc_syms(struct venc_syms_t *out)
	{
		pthread_mutex_lock(&venc_sym_mu);
		if (!cached_venc_syms.get_attr)
			cached_venc_syms.get_attr = (int (*)(int32_t, void *))dlsym(RTLD_DEFAULT, "AX_VENC_GetChnAttr");
		if (!cached_venc_syms.req_idr)
			cached_venc_syms.req_idr = (int (*)(int32_t, int))dlsym(RTLD_DEFAULT, "AX_VENC_RequestIDR");
		if (!cached_venc_syms.set_res)
			cached_venc_syms.set_res = (int (*)(int, int, int))dlsym(RTLD_DEFAULT, "us_ax_set_resolution");
		if (!cached_venc_syms.enable_stream)
			cached_venc_syms.enable_stream = (int (*)(int))dlsym(RTLD_DEFAULT, "us_ax_enable_stream");
		if (!cached_venc_syms.set_fps)
			cached_venc_syms.set_fps = (int (*)(void *, int, uint32_t, uint32_t))dlsym(RTLD_DEFAULT, "us_ax_set_fps");
		*out = cached_venc_syms;
		pthread_mutex_unlock(&venc_sym_mu);
	}

	static int nosig_kvmv_request_idr(int32_t target_type)
	{
		struct venc_syms_t syms;
		resolve_venc_syms(&syms);

		if (!syms.get_attr || !syms.req_idr)
			return -1;

		for (int chn = 0; chn < 4; chn++) {
			unsigned char attr[256] __attribute__((aligned(8)));
			memset(attr, 0, sizeof(attr));
			if (KVMV_NOSIG(syms.get_attr(chn, attr)) != 0)
				continue;
			int32_t en_type = 0;
			memcpy(&en_type, attr, sizeof(en_type));
			if (en_type == target_type)
				return KVMV_NOSIG(syms.req_idr(chn, 1));
		}
		return -1;
	}

	// Returns 1 if any VENC channel needed and received a resolution re-sync, 0 otherwise.
	static int nosig_kvmv_sync_venc_resolution(uint32_t w, uint32_t h,
		uint32_t src_fps, uint32_t dst_fps, int32_t active_type)
	{
		struct venc_syms_t syms;
		resolve_venc_syms(&syms);

		if (!syms.get_attr || !syms.set_res || w == 0 || h == 0)
			return 0;

		int created[4] = {0, 0, 0, 0};
		int fits[4] = {0, 0, 0, 0};
		int active_chn = -1;
		int need_sync = 0;

		for (int chn = 0; chn < 4; chn++) {
			unsigned char attr[256] __attribute__((aligned(8)));
			memset(attr, 0, sizeof(attr));
			if (KVMV_NOSIG(syms.get_attr(chn, attr)) != 0)
				continue;

			int32_t en_type = 0;
			uint32_t max_w = 0, max_h = 0, pic_w = 0, pic_h = 0;
			memcpy(&en_type, attr + 0, sizeof(en_type));
			memcpy(&max_w, attr + 4, sizeof(max_w));
			memcpy(&max_h, attr + 8, sizeof(max_h));
			memcpy(&pic_w, attr + 32, sizeof(pic_w));
			memcpy(&pic_h, attr + 36, sizeof(pic_h));

			created[chn] = 1;
			fits[chn] = (max_w == 0 || w <= max_w) && (max_h == 0 || h <= max_h);
			if (active_type != 0 &&
			    (en_type == active_type ||
			     (active_type == 1002 && (en_type == 26 || en_type == 1002))))
				active_chn = chn;
			if (fits[chn] && (pic_w != w || pic_h != h))
				need_sync = 1;
		}

		if (!need_sync)
			return 0;

		for (int chn = 0; chn < 4; chn++) {
			if (!created[chn] || !fits[chn])
				continue;
			KVMV_NOSIG(syms.set_res(chn, (int)w, (int)h));
			if (syms.set_fps && src_fps > 0)
				KVMV_NOSIG(syms.set_fps(NULL, chn, src_fps, dst_fps));
		}

		if (syms.enable_stream && active_chn >= 0)
			KVMV_NOSIG(syms.enable_stream(active_chn));

		return 1;
	}
*/
import "C"
import (
	"strings"
	"sync"
	"time"
	"unsafe"

	"NanoKVM-Server/config"

	log "github.com/sirupsen/logrus"
)

var (
	kvmVision     *KvmVision
	kvmVisionOnce sync.Once
)

func GetKvmVision() *KvmVision {
	kvmVisionOnce.Do(func() {
		kvmVision = &KvmVision{
			StreamType: STREAM_TYPE_H264_WEBRTC,
		}

		conf := config.GetInstance()
		logLevel := strings.ToLower(conf.Logger.Level)

		logEnable := C.uint8_t(0)
		if logLevel == "debug" {
			logEnable = C.uint8_t(1)
		}

		C.nosig_kvmv_init(logEnable)
		log.Debugf("kvm vision initialized")
	})

	return kvmVision
}

func (k *KvmVision) SetStreamType(streamType uint8) {
	k.StreamType = streamType
}

func (k *KvmVision) SetRateControl(mode uint8) int {
	if mode != RATE_CONTROL_CBR && mode != RATE_CONTROL_VBR {
		log.Debugf("invalid rate control mode: %d", mode)
		return -1
	}

	result := int(C.nosig_kvmv_set_rate_control(
		C.uint8_t(mode),
	))
	if result < 0 {
		log.Debugf("failed to set rate control mode: %d", result)
		return result
	}

	return result
}

func (k *KvmVision) ensureCaptureAwakeBeforeRead() (w, h uint16, woke bool) {
	w, h, _, woke = k.wakeGuard.EnsureAwake()
	if woke && w > 0 && h > 0 {
		GetScreen().RefreshNow()
	}
	return w, h, woke
}

func (k *KvmVision) maybeSyncVencResolution(imgType uint8) {
	now := time.Now().UnixNano()
	prev := k.lastResSync.Load()
	if now-prev < int64(time.Second) {
		return
	}
	if !k.lastResSync.CompareAndSwap(prev, now) {
		return
	}

	w, h, fps, ok := readLiveCaptureMode(defaultLT6911ProcDir)
	if !ok {
		return
	}
	activeType := codecForImageType(imgType)

	k.syncMu.Lock()
	dstFps := uint32(GetScreen().Snapshot().FPS)
	synced := C.nosig_kvmv_sync_venc_resolution(
		C.uint32_t(w),
		C.uint32_t(h),
		C.uint32_t(fps),
		C.uint32_t(dstFps),
		C.int32_t(activeType),
	)
	k.syncMu.Unlock()

	if synced == 1 {
		log.Infof("re-synced VENC channels to live HDMI mode %dx%d@%dfps", w, h, fps)
		GetScreen().RefreshNow()
	}
}

func (k *KvmVision) readImg(width, height uint16, imgType uint8, param uint16) (*C.uint8_t, C.uint32_t, int) {
	if w, h, woke := k.ensureCaptureAwakeBeforeRead(); woke && w > 0 && h > 0 {
		width, height = w, h
	}

	var (
		kvmData  *C.uint8_t
		dataSize C.uint32_t
	)
	result := int(C.nosig_kvmv_read_img(
		C.uint16_t(width),
		C.uint16_t(height),
		C.uint8_t(imgType),
		C.uint16_t(param),
		&kvmData,
		&dataSize,
	))
	if result >= 0 {
		k.wakeGuard.NoteFrameSuccess()
	} else {
		k.maybeSyncVencResolution(imgType)
	}
	return kvmData, dataSize, result
}

func (k *KvmVision) readImgInto(width, height uint16, imgType uint8, param uint16, label string, outBuf *[]byte) ([]byte, int) {
	kvmData, dataSize, result := k.readImg(width, height, imgType, param)
	if result < 0 {
		log.Errorf("failed to read %s: %d", label, result)
		return nil, result
	}
	if kvmData == nil || dataSize == 0 {
		return nil, result
	}

	n := int(dataSize)
	if outBuf != nil {
		if cap(*outBuf) < n {
			*outBuf = make([]byte, n)
		}
		*outBuf = (*outBuf)[:n]
		copy(*outBuf, unsafe.Slice((*byte)(unsafe.Pointer(kvmData)), n))
		return *outBuf, result
	}

	return C.GoBytes(unsafe.Pointer(kvmData), C.int(dataSize)), result
}

func (k *KvmVision) ReadMjpegInto(width uint16, height uint16, quality uint16, outBuf *[]byte) (data []byte, result int) {
	return k.readImgInto(width, height, IMG_MJPEG_TYPE, quality, "MJPEG", outBuf)
}

func (k *KvmVision) ReadMjpeg(width uint16, height uint16, quality uint16) (data []byte, result int) {
	return k.ReadMjpegInto(width, height, quality, nil)
}

func (k *KvmVision) ReadH264Into(width uint16, height uint16, bitRate uint16, outBuf *[]byte) (data []byte, result int) {
	return k.readImgInto(width, height, IMG_H264_TYPE_SPS, bitRate, "H.264", outBuf)
}

func (k *KvmVision) ReadH264(width uint16, height uint16, bitRate uint16) (data []byte, result int) {
	return k.ReadH264Into(width, height, bitRate, nil)
}

func (k *KvmVision) ReadH265Into(width uint16, height uint16, bitRate uint16, outBuf *[]byte) (data []byte, result int) {
	return k.readImgInto(width, height, IMG_H265_TYPE_SPS, bitRate, "H.265", outBuf)
}

func (k *KvmVision) ReadH265(width uint16, height uint16, bitRate uint16) (data []byte, result int) {
	return k.ReadH265Into(width, height, bitRate, nil)
}

func (k *KvmVision) ReadAudioInto(outBuf *[]byte) (data []byte, result int) {
	var (
		kvmData  *C.uint8_t
		dataSize C.uint32_t
	)

	result = int(C.nosig_kvmv_read_audio(&kvmData, &dataSize))
	if result < 0 {
		log.Errorf("failed to read audio: %d", result)
		return nil, result
	}
	if kvmData == nil || dataSize == 0 {
		return nil, result
	}

	n := int(dataSize)
	if outBuf != nil {
		if cap(*outBuf) < n {
			*outBuf = make([]byte, n)
		}
		*outBuf = (*outBuf)[:n]
		copy(*outBuf, unsafe.Slice((*byte)(unsafe.Pointer(kvmData)), n))
		return *outBuf, result
	}

	return C.GoBytes(unsafe.Pointer(kvmData), C.int(dataSize)), result
}

func (k *KvmVision) ReadAudio() (data []byte, result int) {
	return k.ReadAudioInto(nil)
}

func (k *KvmVision) SetFps(fps uint8) int {
	_fps := C.uint8_t(fps)
	result := C.nosig_kvmv_set_fps(_fps)
	return int(result)
}

func (k *KvmVision) GetFps() int {
	return int(C.nosig_kvmv_get_fps())
}

func (k *KvmVision) SetHDMI(enable bool) int {
	hdmiEnable := C.uint8_t(0)
	if enable {
		hdmiEnable = C.uint8_t(1)
	}

	result := int(C.nosig_kvmv_hdmi_control(hdmiEnable))
	if result < 0 {
		log.Errorf("failed to set hdmi to %t", enable)
		return result
	}

	return result
}

func (k *KvmVision) SetGop(gop uint8) int {
	_gop := C.uint8_t(gop)
	result := C.nosig_kvmv_set_gop(_gop)
	return int(result)
}

func (k *KvmVision) Close() {
	C.nosig_kvmv_deinit()
	log.Debugf("stop kvm vision...")
}

// readFrameTo reads one encoded frame and copies it straight into the buffer
// alloc returns (sized n), so the caller's outgoing message is filled with a
// single copy. alloc is not called when there is no frame. It returns the
// frame size and the library's result code.
func (k *KvmVision) readFrameTo(width, height uint16, imgType uint8, param uint16, alloc func(n int) []byte) (n int, result int) {
	kvmData, dataSize, result := k.readImg(width, height, imgType, param)
	if result < 0 {
		log.Errorf("failed to read frame (type %d): %d", imgType, result)
		return 0, result
	}
	if kvmData == nil || dataSize == 0 {
		return 0, result
	}

	n = int(dataSize)
	dst := alloc(n)
	copy(dst[:n], unsafe.Slice((*byte)(unsafe.Pointer(kvmData)), n))
	return n, result
}

// ReadMjpegTo is ReadMjpegInto with a single copy into alloc's buffer.
func (k *KvmVision) ReadMjpegTo(width, height, quality uint16, alloc func(n int) []byte) (int, int) {
	return k.readFrameTo(width, height, IMG_MJPEG_TYPE, quality, alloc)
}

// ReadH264To is ReadH264Into with a single copy into alloc's buffer.
func (k *KvmVision) ReadH264To(width, height, bitRate uint16, alloc func(n int) []byte) (int, int) {
	return k.readFrameTo(width, height, IMG_H264_TYPE_SPS, bitRate, alloc)
}

// ReadH265To is ReadH265Into with a single copy into alloc's buffer.
func (k *KvmVision) ReadH265To(width, height, bitRate uint16, alloc func(n int) []byte) (int, int) {
	return k.readFrameTo(width, height, IMG_H265_TYPE_SPS, bitRate, alloc)
}

// RequestIDR triggers an instant IDR frame on the active H.264/H.265 VENC channel,
// rate-limited to at most once every 200 ms.
func (k *KvmVision) RequestIDR() {
	var targetType int32
	switch k.StreamType {
	case STREAM_TYPE_H264_WEBRTC, STREAM_TYPE_H264_DIRECT:
		targetType = 96
	case STREAM_TYPE_H265_WEBRTC, STREAM_TYPE_H265_DIRECT:
		targetType = 265
	default:
		return
	}

	now := time.Now().UnixNano()
	prev := k.lastIDR.Load()
	if now-prev < int64(200*time.Millisecond) {
		return
	}
	if !k.lastIDR.CompareAndSwap(prev, now) {
		return
	}

	if rc := int(C.nosig_kvmv_request_idr(C.int32_t(targetType))); rc != 0 {
		log.Debugf("RequestIDR(type=%d) returned 0x%x", targetType, uint32(rc))
	}
}
