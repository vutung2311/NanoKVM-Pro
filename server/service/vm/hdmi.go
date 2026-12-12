package vm

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"NanoKVM-Server/proto"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

var (
	LT6911Power               = "/proc/lt6911_info/power"
	LT6911HdmiPower           = "/proc/lt6911_info/hdmi_power"
	LT6911LoopoutPower        = "/proc/lt6911_info/loopout_power"
	HdmiPassthroughConfigFile = "/etc/kvm/hdmi_passthrough"
	HdmiPowerLockFile         = "/run/kvm/hdmi_power.lock"
)

func (s *Service) GetHdmiCapture(c *gin.Context) {
	var rsp proto.Response

	enabled, err := isHdmiEnabled(LT6911Power)
	if err != nil {
		rsp.ErrRsp(c, -1, "failed to get HDMI capture status")
		return
	}

	rsp.OkRspWithData(c, &proto.GetHdmiCaptureRsp{
		Enabled: enabled,
	})
	log.Debugf("get HDMI capture status: %t", enabled)
}

func (s *Service) SetHdmiCapture(c *gin.Context) {
	var req proto.SetHdmiCaptureReq
	var rsp proto.Response

	if err := proto.ParseFormRequest(c, &req); err != nil {
		rsp.ErrRsp(c, -1, "invalid arguments")
		return
	}

	status := "off"
	if req.Enabled {
		status = "on"
	}

	passthroughMu.Lock()
	defer passthroughMu.Unlock()

	if err := withHdmiLock(func() error {
		return os.WriteFile(LT6911Power, []byte(status), 0644)
	}); err != nil {
		rsp.ErrRsp(c, -2, "failed to set HDMI capture status")
		return
	}

	rsp.OkRsp(c)
	log.Debugf("set HDMI capture status: %s", status)
}

func (s *Service) GetHdmiPassthrough(c *gin.Context) {
	var rsp proto.Response

	enabled, err := isHdmiEnabled(LT6911LoopoutPower)
	if err != nil {
		if content, readErr := os.ReadFile(HdmiPassthroughConfigFile); readErr == nil {
			trimmed := strings.TrimSpace(string(content))
			enabled = trimmed == "on" || trimmed == "1"
			rsp.OkRspWithData(c, &proto.GetHdmiPassthroughRsp{
				Enabled: enabled,
			})
			log.Debugf("get HDMI passthrough status from config fallback: %t", enabled)
			return
		}
		rsp.ErrRsp(c, -1, "failed to get HDMI passthrough status")
		return
	}

	rsp.OkRspWithData(c, &proto.GetHdmiPassthroughRsp{
		Enabled: enabled,
	})
	log.Debugf("get HDMI passthrough status: %t", enabled)
}

func (s *Service) SetHdmiPassthrough(c *gin.Context) {
	var req proto.SetHdmiPassthroughReq
	var rsp proto.Response

	if err := proto.ParseFormRequest(c, &req); err != nil {
		rsp.ErrRsp(c, -1, "invalid arguments")
		return
	}

	passthroughMu.Lock()
	defer passthroughMu.Unlock()

	var err error
	var configVal string
	err = withHdmiLock(func() error {
		if req.Enabled {
			configVal = "on"
			return enableHdmiPassthrough()
		}
		configVal = "off"
		return disableHdmiPassthrough()
	})

	if err != nil {
		rsp.ErrRsp(c, -2, "failed to set HDMI passthrough status")
		return
	}

	if writeErr := saveHdmiPassthroughConfig(configVal); writeErr != nil {
		log.Errorf("failed to save HDMI passthrough config: %s", writeErr)
		rsp.ErrRsp(c, -3, "HDMI passthrough applied, but failed to save setting (will revert on reboot)")
		return
	}

	time.Sleep(10 * time.Millisecond)

	rsp.OkRsp(c)
	log.Debugf("set HDMI passthrough status: %t", req.Enabled)
}

func isHdmiEnabled(flag string) (bool, error) {
	content, err := os.ReadFile(flag)
	if err != nil {
		return false, err
	}

	trimmed := strings.TrimSpace(string(content))
	enabled := trimmed == "on" || trimmed == "1"
	return enabled, nil
}

// saveHdmiPassthroughConfig replaces the config file atomically (temp file,
// fsync, rename, fsync dir), so a power loss leaves the old or new value,
// never an empty file that would read as "off" at the next boot.
func saveHdmiPassthroughConfig(val string) error {
	dir := filepath.Dir(HdmiPassthroughConfigFile)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hdmi_passthrough-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }() // no-op after a successful rename

	if _, err := tmp.WriteString(val + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, HdmiPassthroughConfigFile); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// passthroughMu serializes passthrough changes: each one is a multi-step
// power sequence on the splitter, and two interleaved would leave it in a
// mixed state.
var passthroughMu sync.Mutex

// withHdmiLock serializes HDMI/splitter procfs writes with kvm_sleep.py and
// kvmcomm.sh via flock so two writers never interleave a power sequence.
func withHdmiLock(fn func() error) error {
	if HdmiPowerLockFile != "" {
		if err := os.MkdirAll(filepath.Dir(HdmiPowerLockFile), 0755); err != nil {
			log.Warnf("failed to create lock directory for %s: %s", HdmiPowerLockFile, err)
			return fn()
		}
		f, err := os.OpenFile(HdmiPowerLockFile, os.O_CREATE|os.O_RDWR, 0644)
		if err != nil {
			log.Warnf("failed to open HDMI lock %s: %s", HdmiPowerLockFile, err)
			return fn()
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			_ = f.Close()
			log.Warnf("failed to flock HDMI lock %s: %s", HdmiPowerLockFile, err)
			return fn()
		}
		defer func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		}()
	}
	return fn()
}

func InitHdmiPassthrough() {
	passthroughMu.Lock()
	defer passthroughMu.Unlock()

	if _, err := os.Stat(LT6911LoopoutPower); os.IsNotExist(err) {
		return
	}

	_ = withHdmiLock(func() error {
		content, err := os.ReadFile(HdmiPassthroughConfigFile)
		if err == nil {
			val := strings.TrimSpace(string(content))
			desired := val == "on" || val == "1"

			current, err := isHdmiEnabled(LT6911LoopoutPower)
			if err == nil && current == desired {
				log.Infof("HDMI passthrough already matches configured state (%t), skipping hardware re-init", desired)
				return nil
			}

			if desired {
				log.Infof("restoring HDMI passthrough: enabled")
				if err := enableHdmiPassthrough(); err != nil {
					log.Errorf("failed to enable HDMI passthrough: %s", err)
				}
			} else {
				log.Infof("restoring HDMI passthrough: disabled")
				if err := disableHdmiPassthrough(); err != nil {
					log.Errorf("failed to disable HDMI passthrough: %s", err)
				}
			}
			return nil
		}

		// No config file yet. Check current hardware state
		if enabled, err := isHdmiEnabled(LT6911LoopoutPower); err == nil && enabled {
			log.Infof("initializing default HDMI passthrough: enabled")
			if err := enableHdmiPassthrough(); err != nil {
				log.Errorf("failed to initialize HDMI passthrough: %s", err)
			}
			_ = saveHdmiPassthroughConfig("on")
		}
		return nil
	})
}

func enableHdmiPassthrough() error {
	if err := os.WriteFile(LT6911HdmiPower, []byte("0"), 0644); err != nil {
		return err
	}
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(LT6911LoopoutPower, []byte("1"), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(LT6911HdmiPower, []byte("1"), 0644); err != nil {
		return err
	}
	return nil
}

func disableHdmiPassthrough() error {
	captureOn := true
	if enabled, err := isHdmiEnabled(LT6911Power); err == nil {
		captureOn = enabled
	}

	if err := os.WriteFile(LT6911LoopoutPower, []byte("0"), 0644); err != nil {
		return err
	}
	if err := os.WriteFile(LT6911HdmiPower, []byte("0"), 0644); err != nil {
		return err
	}
	// If capture is currently asleep, keep the splitter powered down (SLEEP_COLD)
	// instead of raising HPD with an unpowered LT6911 capture chip.
	if !captureOn {
		return nil
	}
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(LT6911HdmiPower, []byte("1"), 0644); err != nil {
		return err
	}
	return nil
}
