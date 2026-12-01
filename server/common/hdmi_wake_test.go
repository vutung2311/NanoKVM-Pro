package common

import (
	"net"
	"os"
	"path/filepath"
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
