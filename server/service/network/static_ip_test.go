package network

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"NanoKVM-Server/proto"
	"github.com/gin-gonic/gin"
)

func performNetworkRequest(handler gin.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(method, "/api/network/static-ip", bytes.NewBufferString(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	c.Request = req
	handler(c)
	return w
}

func TestGetAndSetStaticIP(t *testing.T) {
	tmpDir := t.TempDir()
	origCfg := staticIPConfigFile
	origApply := applyNetworkFn
	defer func() {
		staticIPConfigFile = origCfg
		applyNetworkFn = origApply
	}()

	staticIPConfigFile = filepath.Join(tmpDir, "eth.nodhcp")
	var wg sync.WaitGroup
	applyCalls := 0
	var mu sync.Mutex
	applyNetworkFn = func() {
		defer wg.Done()
		mu.Lock()
		applyCalls++
		mu.Unlock()
	}

	svc := NewService()

	// 1. Disabled by default
	w := performNetworkRequest(svc.GetStaticIP, http.MethodGet, "")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var getRsp struct {
		Code int                 `json:"code"`
		Data proto.GetStaticIPRsp `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &getRsp); err != nil {
		t.Fatalf("unmarshal get rsp: %v", err)
	}
	if getRsp.Code != 0 || getRsp.Data.Enabled || getRsp.Data.IP != "" {
		t.Fatalf("unexpected disabled response: %+v", getRsp)
	}

	// 2. Enable with 192.168.88.18/24 + comment + custom gw/dns
	wg.Add(1)
	payload := `{"enabled":true,"ip":"# wlan0 static\r\n192.168.88.18/24\r\n192.168.88.19/24 192.168.88.1 1.1.1.1"}`
	w = performNetworkRequest(svc.SetStaticIP, http.MethodPost, payload)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var setRsp proto.Response
	if err := json.Unmarshal(w.Body.Bytes(), &setRsp); err != nil || setRsp.Code != 0 {
		t.Fatalf("unexpected set response: %s (err=%v)", w.Body.String(), err)
	}
	wg.Wait()

	// Verify normalized file written and GetStaticIP roundtrips it
	raw, err := os.ReadFile(staticIPConfigFile)
	if err != nil {
		t.Fatalf("read written config: %v", err)
	}
	if strings.Contains(string(raw), "\r") || !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("expected normalized LF config with trailing newline, got %q", string(raw))
	}

	w = performNetworkRequest(svc.GetStaticIP, http.MethodGet, "")
	if err := json.Unmarshal(w.Body.Bytes(), &getRsp); err != nil {
		t.Fatalf("unmarshal get rsp: %v", err)
	}
	if !getRsp.Data.Enabled || !strings.Contains(getRsp.Data.IP, "192.168.88.18/24") {
		t.Fatalf("unexpected enabled response: %+v", getRsp)
	}

	// 3. Disable removes config and triggers applyNetworkFn
	wg.Add(1)
	w = performNetworkRequest(svc.SetStaticIP, http.MethodPost, `{"enabled":false,"ip":""}`)
	if err := json.Unmarshal(w.Body.Bytes(), &setRsp); err != nil || setRsp.Code != 0 {
		t.Fatalf("unexpected disable response: %s (err=%v)", w.Body.String(), err)
	}
	wg.Wait()
	if _, err := os.Stat(staticIPConfigFile); !os.IsNotExist(err) {
		t.Fatalf("expected config file removed, err=%v", err)
	}

	// 4. Disabling when already absent still succeeds
	wg.Add(1)
	w = performNetworkRequest(svc.SetStaticIP, http.MethodPost, `{"enabled":false,"ip":""}`)
	if err := json.Unmarshal(w.Body.Bytes(), &setRsp); err != nil || setRsp.Code != 0 {
		t.Fatalf("unexpected idempotent disable response: %s (err=%v)", w.Body.String(), err)
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if applyCalls != 3 {
		t.Fatalf("expected 3 applyNetworkFn calls, got %d", applyCalls)
	}
}

func TestSetStaticIPValidation(t *testing.T) {
	tmpDir := t.TempDir()
	origCfg := staticIPConfigFile
	defer func() { staticIPConfigFile = origCfg }()
	staticIPConfigFile = filepath.Join(tmpDir, "eth.nodhcp")

	svc := NewService()
	invalidPayloads := []string{
		`{"enabled":true,"ip":""}`,
		`{"enabled":true,"ip":"# only comment\n"}`,
		`{"enabled":true,"ip":"192.168.88.18"}`,
		`{"enabled":true,"ip":"127.0.0.1/24"}`,
		`{"enabled":true,"ip":"0.0.0.0/24"}`,
		`{"enabled":true,"ip":"192.168.88.18/31"}`,
		`{"enabled":true,"ip":"192.168.88.18/24 not-an-ip"}`,
		`{"enabled":true,"ip":"192.168.88.18/24 192.168.88.1 bad-dns"}`,
	}

	for _, body := range invalidPayloads {
		w := performNetworkRequest(svc.SetStaticIP, http.MethodPost, body)
		var rsp proto.Response
		if err := json.Unmarshal(w.Body.Bytes(), &rsp); err != nil {
			t.Fatalf("unmarshal error for %s: %v", body, err)
		}
		if rsp.Code == 0 {
			t.Fatalf("expected validation failure for %s, got code=0", body)
		}
	}
}

func TestApplyNetworkConfig(t *testing.T) {
	tmpDir := t.TempDir()
	origAction := ifplugdActionPath
	origWifi := wifiScriptPath
	origCarrier := ethCarrierPath
	origDelay := applyNetworkDelay
	defer func() {
		ifplugdActionPath = origAction
		wifiScriptPath = origWifi
		ethCarrierPath = origCarrier
		applyNetworkDelay = origDelay
	}()

	logPath := filepath.Join(tmpDir, "calls.log")
	actionStub := filepath.Join(tmpDir, "kvmcomm")
	wifiStub := filepath.Join(tmpDir, "wifi.sh")
	carrierFile := filepath.Join(tmpDir, "carrier")

	writeStub := func(path, name string) {
		script := "#!/bin/sh\necho \"" + name + " $*\" >> \"" + logPath + "\"\n"
		if err := os.WriteFile(path, []byte(script), 0755); err != nil {
			t.Fatalf("write stub %s: %v", path, err)
		}
	}
	writeStub(actionStub, "ifplugd")
	writeStub(wifiStub, "wifi")

	ifplugdActionPath = actionStub
	wifiScriptPath = wifiStub
	ethCarrierPath = carrierFile
	applyNetworkDelay = time.Millisecond

	// Carrier 0 -> skips eth0, runs wifi.sh apply_ip
	if err := os.WriteFile(carrierFile, []byte("0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	applyNetworkConfig()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != "wifi apply_ip" {
		t.Fatalf("expected only 'wifi apply_ip' on carrier=0, got %q", string(raw))
	}

	// Carrier 1 -> runs both ifplugd eth0 up and wifi.sh apply_ip
	_ = os.Remove(logPath)
	if err := os.WriteFile(carrierFile, []byte("1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	applyNetworkConfig()
	raw, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	expected := "ifplugd eth0 up\nwifi apply_ip"
	if strings.TrimSpace(string(raw)) != expected {
		t.Fatalf("expected %q on carrier=1, got %q", expected, string(raw))
	}
}
