package common

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	defaultLT6911ProcDir    = "/proc/lt6911_info"
	defaultSleepSockPath    = "/run/kvm/kvm_sleep_sock"
	sleepMsgVencActive      = byte(1)
	hdmiWakePollInterval    = 100 * time.Millisecond
	hdmiWakeTimeout         = 6 * time.Second
	hdmiWakeRecheckInterval = 2 * time.Second
	hdmiWakeTimeoutCooldown = 10 * time.Second
)

func readProcTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func readProcUint16(path string) (uint16, error) {
	raw, err := readProcTrimmed(path)
	if err != nil {
		return 0, err
	}
	v, err := strconv.ParseUint(raw, 10, 16)
	if err != nil {
		return 0, err
	}
	return uint16(v), nil
}

// readLiveCaptureMode reports whether lt6911_manage currently has an active,
// non-zero capture mode ready to feed VIN/VENC.
func readLiveCaptureMode(procDir string) (width, height, fps uint16, ok bool) {
	status, err := readProcTrimmed(filepath.Join(procDir, "status"))
	if err != nil || (status != "stable" && status != "new res") {
		return 0, 0, 0, false
	}

	w, err := readProcUint16(filepath.Join(procDir, "width"))
	if err != nil || w == 0 {
		return 0, 0, 0, false
	}
	h, err := readProcUint16(filepath.Join(procDir, "height"))
	if err != nil || h == 0 {
		return 0, 0, 0, false
	}

	f, err := readProcUint16(filepath.Join(procDir, "fps"))
	if err != nil {
		if !os.IsNotExist(err) {
			return 0, 0, 0, false
		}
		f = 0
	} else if f == 0 {
		return 0, 0, 0, false
	}

	return w, h, f, true
}

// isLT6911Asleep reports whether either the capture chip or HDMI splitter is
// currently powered off by kvm-sleep.
func isLT6911Asleep(procDir string) (asleep bool, power, hdmiPower string) {
	p, errP := readProcTrimmed(filepath.Join(procDir, "power"))
	h, errH := readProcTrimmed(filepath.Join(procDir, "hdmi_power"))
	if (errP == nil && p == "off") || (errH == nil && h == "off") {
		return true, p, h
	}
	return false, p, h
}

func notifySleepVencActive(sockPath string) error {
	conn, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()

	_, err = conn.Write([]byte{sleepMsgVencActive})
	return err
}

// waitForHDMIWakeBeforeInit wakes LT6911 via kvm-sleep and waits until a valid
// mode locks when VENC is about to initialize while the capture chip is asleep.
// When the chip is already powered on (even with no host signal), it returns
// immediately so startup never stalls.
func waitForHDMIWakeBeforeInit(procDir, sockPath string, timeout, pollInterval time.Duration) (w, h, fps uint16, woke bool) {
	asleep, power, hdmiPower := isLT6911Asleep(procDir)
	if w, h, fps, ok := readLiveCaptureMode(procDir); ok && !asleep {
		return w, h, fps, false
	}
	if !asleep {
		return 0, 0, 0, false
	}

	log.Infof("HDMI capture asleep (power=%s, hdmi_power=%s); waking before VENC init", power, hdmiPower)
	if err := notifySleepVencActive(sockPath); err != nil {
		log.Debugf("notify kvm-sleep venc_active failed: %v", err)
	}

	if pollInterval <= 0 {
		pollInterval = 10 * time.Millisecond
	}
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		if asleepNow, _, _ := isLT6911Asleep(procDir); !asleepNow {
			if w, h, fps, ok := readLiveCaptureMode(procDir); ok {
				log.Infof("HDMI capture awake at %dx%d@%dfps in %v", w, h, fps, time.Since(start))
				return w, h, fps, true
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(pollInterval)
	}

	log.Warnf("timed out after %v waiting for HDMI capture wake; proceeding with encoder init", timeout)
	return 0, 0, 0, false
}

// hdmiWakeGuard ensures LT6911 is woken via kvm-sleep before libkvm initializes
// or re-initializes Axera VENC after an idle sleep, while keeping the active
// 60 fps read path lock-free and syscall-free.
type hdmiWakeGuard struct {
	procDir         string
	sockPath        string
	wakeTimeout     time.Duration
	pollInterval    time.Duration
	recheckInterval time.Duration
	timeoutCooldown time.Duration
	nowFn           func() time.Time

	mu                    sync.Mutex
	lastFrameUnixNs       atomic.Int64
	lastCheckUnixNs       atomic.Int64
	lastWakeTimeoutUnixNs atomic.Int64
}

func (g *hdmiWakeGuard) getProcDir() string {
	if g.procDir != "" {
		return g.procDir
	}
	return defaultLT6911ProcDir
}

func (g *hdmiWakeGuard) getSockPath() string {
	if g.sockPath != "" {
		return g.sockPath
	}
	return defaultSleepSockPath
}

func (g *hdmiWakeGuard) getWakeTimeout() time.Duration {
	if g.wakeTimeout > 0 {
		return g.wakeTimeout
	}
	return hdmiWakeTimeout
}

func (g *hdmiWakeGuard) getPollInterval() time.Duration {
	if g.pollInterval > 0 {
		return g.pollInterval
	}
	return hdmiWakePollInterval
}

func (g *hdmiWakeGuard) getRecheckInterval() time.Duration {
	if g.recheckInterval > 0 {
		return g.recheckInterval
	}
	return hdmiWakeRecheckInterval
}

func (g *hdmiWakeGuard) getTimeoutCooldown() time.Duration {
	if g.timeoutCooldown > 0 {
		return g.timeoutCooldown
	}
	return hdmiWakeTimeoutCooldown
}

func (g *hdmiWakeGuard) now() time.Time {
	if g.nowFn != nil {
		return g.nowFn()
	}
	return time.Now()
}

func (g *hdmiWakeGuard) recentlyChecked(nowNs int64) bool {
	recheckNs := int64(g.getRecheckInterval())
	if last := g.lastFrameUnixNs.Load(); last != 0 && nowNs-last < recheckNs {
		return true
	}
	if last := g.lastCheckUnixNs.Load(); last != 0 && nowNs-last < recheckNs {
		return true
	}
	return false
}

// NoteFrameSuccess marks the capture pipeline active so steady-state frame reads
// skip procfs checks on the hot path.
func (g *hdmiWakeGuard) NoteFrameSuccess() {
	g.lastFrameUnixNs.Store(g.now().UnixNano())
}

// EnsureAwake checks whether LT6911 needs waking once frames have been idle or
// stopped, serializing concurrent callers so only one wake is issued.
func (g *hdmiWakeGuard) EnsureAwake() (w, h, fps uint16, woke bool) {
	nowNs := g.now().UnixNano()
	if g.recentlyChecked(nowNs) {
		return 0, 0, 0, false
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	nowNs = g.now().UnixNano()
	if g.recentlyChecked(nowNs) {
		return 0, 0, 0, false
	}

	asleep, _, _ := isLT6911Asleep(g.getProcDir())
	if !asleep {
		g.lastCheckUnixNs.Store(nowNs)
		return 0, 0, 0, false
	}

	if lastTO := g.lastWakeTimeoutUnixNs.Load(); lastTO != 0 && nowNs-lastTO < int64(g.getTimeoutCooldown()) {
		g.lastCheckUnixNs.Store(nowNs)
		return 0, 0, 0, false
	}

	w, h, fps, woke = waitForHDMIWakeBeforeInit(
		g.getProcDir(),
		g.getSockPath(),
		g.getWakeTimeout(),
		g.getPollInterval(),
	)
	doneNs := g.now().UnixNano()
	g.lastCheckUnixNs.Store(doneNs)
	if woke {
		g.lastWakeTimeoutUnixNs.Store(0)
	} else {
		g.lastWakeTimeoutUnixNs.Store(doneNs)
	}
	return w, h, fps, woke
}

func codecForImageType(imgType uint8) int32 {
	switch imgType {
	case IMG_MJPEG_TYPE:
		return 1002
	case IMG_H264_TYPE_SPS, IMG_H264_TYPE_PPS, IMG_H264_TYPE_IF, IMG_H264_TYPE_PF:
		return 96
	case IMG_H265_TYPE_SPS, IMG_H265_TYPE_PPS, IMG_H265_TYPE_IF, IMG_H265_TYPE_PF:
		return 265
	default:
		return 0
	}
}
