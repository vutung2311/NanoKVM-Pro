package network

import (
	"NanoKVM-Server/proto"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

const (
	StaticIPConfigFile = "/boot/eth.nodhcp"
)

var (
	staticIPConfigFile = StaticIPConfigFile
	ifplugdActionPath  = "/etc/ifplugd/action.d/kvmcomm"
	staticIPScriptPath = "/kvmcomm/scripts/static_ip.sh"
	ethCarrierPath     = "/sys/class/net/eth0/carrier"
	applyNetworkDelay  = 500 * time.Millisecond
	applyNetworkFn     = applyNetworkConfig
	staticIPApplyMu    sync.Mutex
)

func (s *Service) GetStaticIP(c *gin.Context) {
	var rsp proto.Response

	data := &proto.GetStaticIPRsp{}

	if isStaticIPEnabled() {
		content, err := os.ReadFile(staticIPConfigFile)
		if err != nil {
			log.Errorf("failed to read static ip config: %v", err)
			rsp.ErrRsp(c, -1, "read static ip failed.")
			return
		}

		data.Enabled = true
		data.IP = string(content)
	}

	rsp.OkRspWithData(c, data)
	log.Debugf("get static ip: %v", data)
}

func (s *Service) SetStaticIP(c *gin.Context) {
	var req proto.SetStaticIPReq
	var rsp proto.Response

	if err := proto.ParseFormRequest(c, &req); err != nil {
		rsp.ErrRsp(c, -1, "invalid arguments")
		return
	}

	if (req.Enabled && strings.TrimSpace(req.IP) == "") || (!req.Enabled && req.IP != "") {
		rsp.ErrRsp(c, -2, "invalid arguments")
		return
	}

	if req.Enabled {
		if err := validateStaticIPConfig(req.IP); err != nil {
			rsp.ErrRsp(c, -2, fmt.Sprintf("invalid arguments: %v", err))
			return
		}

		normalized := normalizeStaticIPConfig(req.IP)
		if err := os.WriteFile(staticIPConfigFile, []byte(normalized), 0644); err != nil {
			log.Errorf("failed to write %s: %v", staticIPConfigFile, err)
			rsp.ErrRsp(c, -3, "enable static ip failed")
			return
		}
	} else {
		if err := os.Remove(staticIPConfigFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Errorf("failed to remove %s: %v", staticIPConfigFile, err)
			rsp.ErrRsp(c, -4, "disable static ip failed")
			return
		}
	}

	rsp.OkRsp(c)
	log.Debugf("set static ip: %v", req)

	go applyNetworkFn()
}

func normalizeStaticIPConfig(content string) string {
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	if normalized != "" && !strings.HasSuffix(normalized, "\n") {
		normalized += "\n"
	}
	return normalized
}

func validateStaticIPConfig(content string) error {
	normalized := normalizeStaticIPConfig(content)
	lines := strings.Split(normalized, "\n")

	validEntries := 0
	for i, rawLine := range lines {
		line := rawLine
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		addrStr, prefixStr, ok := strings.Cut(fields[0], "/")
		if !ok {
			return fmt.Errorf("line %d: invalid CIDR %q", i+1, fields[0])
		}
		if err := validateStaticIPv4(addrStr); err != nil {
			return fmt.Errorf("line %d: %w", i+1, err)
		}

		prefix, err := strconv.Atoi(prefixStr)
		if err != nil || prefix < 1 || prefix > 32 {
			return fmt.Errorf("line %d: invalid prefix length %q", i+1, prefixStr)
		}

		if len(fields) < 2 {
			if prefix > 30 {
				return fmt.Errorf("line %d: gateway is required for /%d", i+1, prefix)
			}
		} else {
			if err := validateStaticIPv4(fields[1]); err != nil {
				return fmt.Errorf("line %d: invalid gateway: %w", i+1, err)
			}
			for _, dns := range fields[2:] {
				if err := validateStaticIPv4(dns); err != nil {
					return fmt.Errorf("line %d: invalid DNS: %w", i+1, err)
				}
			}
		}

		validEntries++
	}

	if validEntries == 0 {
		return errors.New("at least one static IP entry is required")
	}

	return nil
}

func validateStaticIPv4(raw string) error {
	ip := net.ParseIP(raw)
	if ip == nil {
		return fmt.Errorf("invalid IPv4 address %q", raw)
	}
	v4 := ip.To4()
	if v4 == nil {
		return fmt.Errorf("address %q is not IPv4", raw)
	}
	if v4.IsUnspecified() || v4.IsLoopback() {
		return fmt.Errorf("address %q cannot be unspecified or loopback", raw)
	}
	return nil
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode().Perm()&0111 != 0
}

func applyNetworkConfig() {
	staticIPApplyMu.Lock()
	defer staticIPApplyMu.Unlock()

	time.Sleep(applyNetworkDelay)

	if carrier, err := os.ReadFile(ethCarrierPath); err == nil && strings.TrimSpace(string(carrier)) == "1" {
		if isExecutable(ifplugdActionPath) {
			if out, err := exec.Command(ifplugdActionPath, "eth0", "up").CombinedOutput(); err != nil {
				log.Errorf("failed to apply eth0 network config via %s: %v, out: %s", ifplugdActionPath, err, strings.TrimSpace(string(out)))
			}
		} else if isStaticIPEnabled() && isExecutable(staticIPScriptPath) {
			if out, err := exec.Command(staticIPScriptPath, "apply", "eth0").CombinedOutput(); err != nil {
				log.Errorf("failed to apply eth0 static IP via %s: %v, out: %s", staticIPScriptPath, err, strings.TrimSpace(string(out)))
			}
		}
	}

	if isExecutable(wifiScriptPath) {
		if out, err := exec.Command(wifiScriptPath, "apply_ip").CombinedOutput(); err != nil {
			log.Errorf("failed to apply wlan0 network config via %s: %v, out: %s", wifiScriptPath, err, strings.TrimSpace(string(out)))
		}
	}
}

func isStaticIPEnabled() bool {
	_, err := os.Stat(staticIPConfigFile)
	return err == nil
}
