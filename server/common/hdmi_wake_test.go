package common

import (
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeProcFixture(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, val := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(val), 0644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func TestWaitForHDMIWakeAlreadyAwake(t *testing.T) {
	dir := t.TempDir()
	writeProcFixture(t, dir, map[string]string{
		"power":      "on\n",
		"hdmi_power": "on\n",
		"status":     "stable\n",
		"width":      "2560\n",
		"height":     "1440\n",
		"fps":        "59\n",
	})

	start := time.Now()
	w, h, fps, woke := waitForHDMIWakeBeforeInit(dir, filepath.Join(t.TempDir(), "missing.sock"), 2*time.Second, 20*time.Millisecond)
	if woke {
		t.Fatalf("expected woke=false when already awake")
	}
	if w != 2560 || h != 1440 || fps != 59 {
		t.Fatalf("unexpected mode %dx%d@%d", w, h, fps)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("took too long when already awake: %v", elapsed)
	}
}

func TestWaitForHDMIWakePoweredOnNoSignalDoesNotBlock(t *testing.T) {
	dir := t.TempDir()
	writeProcFixture(t, dir, map[string]string{
		"power":      "on\n",
		"hdmi_power": "on\n",
		"status":     "disappear\n",
		"width":      "0\n",
		"height":     "0\n",
		"fps":        "0\n",
	})

	start := time.Now()
	w, h, fps, woke := waitForHDMIWakeBeforeInit(dir, filepath.Join(t.TempDir(), "missing.sock"), 2*time.Second, 20*time.Millisecond)
	if woke || w != 0 || h != 0 || fps != 0 {
		t.Fatalf("unexpected result (%d,%d,%d,%v)", w, h, fps, woke)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("blocked when powered on with no signal: %v", elapsed)
	}
}

func TestWaitForHDMIWakeFromSleep(t *testing.T) {
	dir := t.TempDir()
	writeProcFixture(t, dir, map[string]string{
		"power":      "off\n",
		"hdmi_power": "off\n",
		"status":     "disappear\n",
		"width":      "0\n",
		"height":     "0\n",
		"fps":        "0\n",
	})

	sockPath := filepath.Join(t.TempDir(), "s.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var gotByte atomic.Uint32
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var buf [4]byte
		n, err := conn.Read(buf[:])
		if err == nil && n > 0 {
			gotByte.Store(uint32(buf[0]))
		}
		time.Sleep(80 * time.Millisecond)
		writeProcFixture(t, dir, map[string]string{
			"power":      "on\n",
			"hdmi_power": "on\n",
			"status":     "stable\n",
			"width":      "2560\n",
			"height":     "1440\n",
			"fps":        "59\n",
		})
	}()

	w, h, fps, woke := waitForHDMIWakeBeforeInit(dir, sockPath, 2*time.Second, 20*time.Millisecond)
	<-done

	if !woke {
		t.Fatalf("expected woke=true")
	}
	if gotByte.Load() != uint32(sleepMsgVencActive) {
		t.Fatalf("expected sleep byte %d, got %d", sleepMsgVencActive, gotByte.Load())
	}
	if w != 2560 || h != 1440 || fps != 59 {
		t.Fatalf("unexpected woken mode %dx%d@%d", w, h, fps)
	}
}

func TestScreenZeroResolutionFastRefreshAndRefreshNow(t *testing.T) {
	dir := t.TempDir()
	wPath := filepath.Join(dir, "width")
	hPath := filepath.Join(dir, "height")
	writeProcFixture(t, dir, map[string]string{
		"width":  "0\n",
		"height": "0\n",
	})

	s := &Screen{
		widthPath:  wPath,
		heightPath: hPath,
		BitRate:    8000,
		GOP:        50,
		Quality:    80,
		lastCheck:  time.Now(),
	}

	p := s.Check()
	if p.Width != 0 || p.Height != 0 {
		t.Fatalf("expected initial 0x0, got %dx%d", p.Width, p.Height)
	}

	writeProcFixture(t, dir, map[string]string{
		"width":  "2560\n",
		"height": "1440\n",
	})

	// Zero-resolution mode must refresh within ~500ms rather than waiting 5s.
	time.Sleep(550 * time.Millisecond)
	p = s.Check()
	if p.Width != 2560 || p.Height != 1440 {
		t.Fatalf("expected 2560x1440 after 550ms, got %dx%d", p.Width, p.Height)
	}

	writeProcFixture(t, dir, map[string]string{
		"width":  "1920\n",
		"height": "1080\n",
	})
	p = s.RefreshNow()
	if p.Width != 1920 || p.Height != 1080 {
		t.Fatalf("expected immediate RefreshNow 1920x1080, got %dx%d", p.Width, p.Height)
	}
}

func listenWakeResponder(t *testing.T, sockPath string, onWake func()) *atomic.Int32 {
	t.Helper()
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var count atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var buf [4]byte
			n, err := conn.Read(buf[:])
			_ = conn.Close()
			if err == nil && n > 0 && buf[0] == sleepMsgVencActive {
				count.Add(1)
				if onWake != nil {
					onWake()
				}
			}
		}
	}()
	return &count
}

func TestHDMIWakeGuardWakesAcrossMultipleSleepCycles(t *testing.T) {
	dir := t.TempDir()
	writeProcFixture(t, dir, map[string]string{
		"power":      "off\n",
		"hdmi_power": "off\n",
		"status":     "disappear\n",
		"width":      "0\n",
		"height":     "0\n",
		"fps":        "0\n",
	})

	sockPath := filepath.Join(t.TempDir(), "sleep.sock")
	var wakeRes atomic.Int32
	wakeCount := listenWakeResponder(t, sockPath, func() {
		if wakeRes.Load() == 0 {
			writeProcFixture(t, dir, map[string]string{
				"power":      "on\n",
				"hdmi_power": "on\n",
				"status":     "stable\n",
				"width":      "2560\n",
				"height":     "1440\n",
				"fps":        "59\n",
			})
			return
		}
		writeProcFixture(t, dir, map[string]string{
			"power":      "on\n",
			"hdmi_power": "on\n",
			"status":     "stable\n",
			"width":      "1920\n",
			"height":     "1080\n",
			"fps":        "60\n",
		})
	})

	var nowNs atomic.Int64
	nowNs.Store(time.Unix(1700000000, 0).UnixNano())
	guard := hdmiWakeGuard{
		procDir:         dir,
		sockPath:        sockPath,
		wakeTimeout:     2 * time.Second,
		pollInterval:    10 * time.Millisecond,
		recheckInterval: 2 * time.Second,
		timeoutCooldown: 10 * time.Second,
		nowFn:           func() time.Time { return time.Unix(0, nowNs.Load()) },
	}

	// Cycle 1: wakes from initial sleep.
	w, h, fps, woke := guard.EnsureAwake()
	if !woke || w != 2560 || h != 1440 || fps != 59 {
		t.Fatalf("cycle 1 unexpected result (%d,%d,%d,%v)", w, h, fps, woke)
	}
	if wakeCount.Load() != 1 {
		t.Fatalf("expected 1 wake after cycle 1, got %d", wakeCount.Load())
	}

	// Hot path while frames are succeeding skips procfs and socket checks.
	guard.NoteFrameSuccess()
	nowNs.Add(int64(500 * time.Millisecond))
	writeProcFixture(t, dir, map[string]string{"power": "off\n", "hdmi_power": "off\n"})
	w, h, fps, woke = guard.EnsureAwake()
	if woke || w != 0 || h != 0 || fps != 0 || wakeCount.Load() != 1 {
		t.Fatalf("expected fast-path skip, got (%d,%d,%d,%v) wakes=%d", w, h, fps, woke, wakeCount.Load())
	}

	// Cycle 2: after idle (> recheckInterval), guard wakes LT6911 again.
	wakeRes.Store(1)
	writeProcFixture(t, dir, map[string]string{
		"power":      "off\n",
		"hdmi_power": "off\n",
		"status":     "disappear\n",
		"width":      "0\n",
		"height":     "0\n",
		"fps":        "0\n",
	})
	nowNs.Add(int64(3 * time.Second))
	w, h, fps, woke = guard.EnsureAwake()
	if !woke || w != 1920 || h != 1080 || fps != 60 {
		t.Fatalf("cycle 2 unexpected result (%d,%d,%d,%v)", w, h, fps, woke)
	}
	if wakeCount.Load() != 2 {
		t.Fatalf("expected 2 wakes after cycle 2, got %d", wakeCount.Load())
	}
}

func TestHDMIWakeGuardTimeoutCooldownPreventsBusyLoop(t *testing.T) {
	dir := t.TempDir()
	writeProcFixture(t, dir, map[string]string{
		"power":      "off\n",
		"hdmi_power": "off\n",
		"status":     "disappear\n",
		"width":      "0\n",
		"height":     "0\n",
		"fps":        "0\n",
	})

	sockPath := filepath.Join(t.TempDir(), "missing.sock")
	var nowNs atomic.Int64
	nowNs.Store(time.Unix(1700000000, 0).UnixNano())
	guard := hdmiWakeGuard{
		procDir:         dir,
		sockPath:        sockPath,
		wakeTimeout:     50 * time.Millisecond,
		pollInterval:    10 * time.Millisecond,
		recheckInterval: 2 * time.Second,
		timeoutCooldown: 10 * time.Second,
		nowFn:           func() time.Time { return time.Unix(0, nowNs.Load()) },
	}

	// Attempt 1 times out (~50ms).
	start := time.Now()
	_, _, _, woke := guard.EnsureAwake()
	if woke {
		t.Fatalf("expected woke=false on timeout")
	}
	if time.Since(start) < 40*time.Millisecond {
		t.Fatalf("expected initial wake attempt to wait ~50ms")
	}

	// After recheckInterval (3s) but within timeoutCooldown (10s), return immediately without blocking.
	nowNs.Add(int64(3 * time.Second))
	start = time.Now()
	_, _, _, woke = guard.EnsureAwake()
	if woke {
		t.Fatalf("expected woke=false during cooldown")
	}
	if elapsed := time.Since(start); elapsed > 20*time.Millisecond {
		t.Fatalf("expected instant cooldown skip, blocked for %v", elapsed)
	}

	// Once cooldown elapses (+8s => 11s total), next attempt wakes cleanly.
	wakeCount := listenWakeResponder(t, sockPath, func() {
		writeProcFixture(t, dir, map[string]string{
			"power":      "on\n",
			"hdmi_power": "on\n",
			"status":     "stable\n",
			"width":      "2560\n",
			"height":     "1440\n",
			"fps":        "59\n",
		})
	})
	nowNs.Add(int64(8 * time.Second))
	w, h, fps, woke := guard.EnsureAwake()
	if !woke || w != 2560 || h != 1440 || fps != 59 || wakeCount.Load() != 1 {
		t.Fatalf("expected wake after cooldown, got (%d,%d,%d,%v) wakes=%d", w, h, fps, woke, wakeCount.Load())
	}
}

func TestHDMIWakeGuardConcurrentSingleWake(t *testing.T) {
	dir := t.TempDir()
	writeProcFixture(t, dir, map[string]string{
		"power":      "off\n",
		"hdmi_power": "off\n",
		"status":     "disappear\n",
		"width":      "0\n",
		"height":     "0\n",
		"fps":        "0\n",
	})

	sockPath := filepath.Join(t.TempDir(), "concurrent.sock")
	wakeCount := listenWakeResponder(t, sockPath, func() {
		time.Sleep(40 * time.Millisecond)
		writeProcFixture(t, dir, map[string]string{
			"power":      "on\n",
			"hdmi_power": "on\n",
			"status":     "stable\n",
			"width":      "2560\n",
			"height":     "1440\n",
			"fps":        "59\n",
		})
	})

	var nowNs atomic.Int64
	nowNs.Store(time.Unix(1700000000, 0).UnixNano())
	guard := hdmiWakeGuard{
		procDir:         dir,
		sockPath:        sockPath,
		wakeTimeout:     2 * time.Second,
		pollInterval:    10 * time.Millisecond,
		recheckInterval: 2 * time.Second,
		timeoutCooldown: 10 * time.Second,
		nowFn:           func() time.Time { return time.Unix(0, nowNs.Load()) },
	}

	const workers = 4
	var wg sync.WaitGroup
	var wokeSuccess atomic.Int32
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			w, h, fps, woke := guard.EnsureAwake()
			if woke {
				if w != 2560 || h != 1440 || fps != 59 {
					t.Errorf("unexpected mode %dx%d@%d", w, h, fps)
				}
				wokeSuccess.Add(1)
			}
		}()
	}
	wg.Wait()

	if wakeCount.Load() != 1 {
		t.Fatalf("expected exactly 1 wake signal across %d concurrent callers, got %d", workers, wakeCount.Load())
	}
	if wokeSuccess.Load() != 1 {
		t.Fatalf("expected exactly 1 caller to report woke=true, got %d", wokeSuccess.Load())
	}
}
