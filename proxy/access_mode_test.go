package proxy

import (
	"encoding/json"
	"fmt"
	"kiro-proxy/rules"
	"kiro-proxy/store"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestProxyAccessReportsBoundModeUntilListenersAreRecreated(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	stats := store.NewStats(db)
	t.Cleanup(stats.Close)
	cfg := &rules.Config{}
	cfg.Proxy.Port = 18081
	s := &Server{cfg: cfg, db: db, stats: stats, hub: NewHub()}
	t.Cleanup(s.hub.Close)

	for _, step := range []struct {
		name, bind, save, saved, active string
		restart                         bool
	}{
		{"startup default", "127.0.0.1", "", "local", "local", false},
		{"save LAN", "127.0.0.1", "lan", "lan", "local", true},
		{"remount LAN", "0.0.0.0", "", "lan", "lan", false},
		{"save local", "0.0.0.0", "local", "local", "lan", true},
		{"cancel pending switch", "0.0.0.0", "lan", "lan", "lan", false},
		{"save local again", "0.0.0.0", "local", "local", "lan", true},
		{"remount local", "127.0.0.1", "", "local", "local", false},
	} {
		t.Run(step.name, func(t *testing.T) {
			// Represent the listener registered by Start without opening a LAN socket.
			s.mitmServer = newHTTPServer(step.bind+":18081", nil)
			s.mitmRunning.Store(true)
			s.uiRunning.Store(true)
			var access struct {
				Mode            string `json:"mode"`
				LAN             bool   `json:"lan"`
				ActiveMode      string `json:"active_mode"`
				RestartRequired bool   `json:"restart_required"`
				BindHost        string `json:"bind_host"`
				Host            string `json:"host"`
				ProxyURL        string `json:"proxy_url"`
			}
			method, body := http.MethodGet, ""
			if step.save != "" {
				method, body = http.MethodPut, fmt.Sprintf(`{"mode":%q}`, step.save)
			}
			readProxyHandler(t, s.handleProxyAccessMode, method, "/api/proxy-access-mode", body, &access)
			if access.Mode != step.saved || access.LAN != (step.saved == "lan") || access.ActiveMode != step.active || access.BindHost != step.bind || access.RestartRequired != step.restart {
				t.Errorf("access state = %+v, want saved %s, bound %s (%s), restart required %t", access, step.saved, step.bind, step.active, step.restart)
			}
			var service serviceStatusResp
			readProxyHandler(t, s.handleServiceStatus, http.MethodGet, "/api/service/status", "", &service)
			if service.AccessMode != step.active || service.LAN != (step.active == "lan") || service.BindHost != step.bind {
				t.Errorf("service reports mode %q, LAN %t, bind host %q", service.AccessMode, service.LAN, service.BindHost)
			}
			if access.Host != service.Host || access.ProxyURL != "http://"+service.Host+":18081" || access.ProxyURL != service.ProxyURL || service.UIURL != "http://"+service.Host+":18082" {
				t.Errorf("inconsistent access URL %q, service proxy %q, UI %q", access.ProxyURL, service.ProxyURL, service.UIURL)
			}
			if ip := net.ParseIP(access.Host); ip == nil || ip.IsUnspecified() || (step.active == "local" && access.Host != "127.0.0.1") {
				t.Errorf("host %q is invalid for the currently bound %s mode", access.Host, step.active)
			}
			if step.active == "lan" {
				remote := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				if allowed := s.allowLocalCompatRequest(remote); allowed != (step.saved == "lan") {
					t.Errorf("remote local-compat request allowed = %t with saved mode %s", allowed, step.saved)
				}
			}
		})
	}
}

func TestKiroProxyStatusAndConfigurationFollowCurrentListener(t *testing.T) {
	root := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("APPDATA", root)
	} else {
		t.Setenv("HOME", root)
	}
	settingsPath := getKiroSettingsPath()
	db, err := store.Open(filepath.Join(root, "proxy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	port := listener.Addr().(*net.TCPAddr).Port
	portText := strconv.Itoa(port)
	cfg := &rules.Config{}
	cfg.Proxy.Port = port
	s := &Server{cfg: cfg, db: db, mitmServer: newHTTPServer(listener.Addr().String(), nil)}
	localTarget := "http://127.0.0.1:" + portText
	readStatus := func() kiroProxyStatus {
		t.Helper()
		var status kiroProxyStatus
		readProxyHandler(t, s.handleKiroProxy, http.MethodGet, "/api/kiro-proxy", "", &status)
		return status
	}

	if err := db.SetSetting(proxyAccessKey, "lan"); err != nil {
		t.Fatal(err)
	}
	first := readStatus()
	if first.Configured || first.Error != "" || first.TargetProxy != localTarget {
		t.Fatalf("first-time Kiro status with pending LAN change = %+v, want target %s", first, localTarget)
	}
	prepare := func(inject bool) (kiroLaunchPlan, error) {
		if !inject {
			t.Error("one-click configuration should inject the proxy CA")
		}
		return kiroLaunchPlan{}, nil
	}
	launch := func(kiroLaunchPlan, *TrafficLogger) error { return nil }
	result := configureKiroProxyAt(first.TargetProxy, nil, settingsPath, prepare, launch)
	if !result.OK {
		t.Errorf("first-time configuration: %s", result.Message)
	}
	if got := readStatus(); !got.Configured || got.CurrentProxy != localTarget {
		t.Errorf("Kiro status after configuration = %+v", got)
	}

	s.mitmServer = newHTTPServer("0.0.0.0:"+portText, nil)
	if got := readStatus(); !got.Configured || got.TargetProxy != localTarget {
		t.Errorf("Kiro status after remount to LAN = %+v, want existing loopback config owned", got)
	}
	if err := db.SetSetting(proxyAccessKey, "local"); err != nil {
		t.Fatal(err)
	}
	// This alias reaches the wildcard listener but is outside the exact local bind.
	alias := "http://127.0.0.2:" + portText
	if err := writeKiroSettings(settingsPath, map[string]interface{}{"http.proxy": alias}); err != nil {
		t.Fatal(err)
	}
	if got := readStatus(); !got.Configured || got.TargetProxy != localTarget {
		t.Errorf("pending local change lost the currently reachable alias: %+v", got)
	}
	s.mitmServer = newHTTPServer(listener.Addr().String(), nil)
	local := readStatus()
	if local.Configured || local.TargetProxy != localTarget {
		t.Errorf("Kiro status after remount to local = %+v, want unreachable alias unowned", local)
	}
	if result := configureKiroProxyAt(local.TargetProxy, nil, settingsPath, prepare, launch); !result.OK {
		t.Fatalf("reconfigure Kiro for current listener: %s", result.Message)
	}
	if got := readStatus(); !got.Configured || got.CurrentProxy != localTarget || got.OriginalProxy != "" {
		t.Errorf("Kiro reconfiguration should keep the original backup: %+v", got)
	}
	if backup, err := os.ReadFile(settingsPath + ".proxy-backup"); err != nil || len(backup) != 0 {
		t.Errorf("backup should retain the original empty proxy, got %q (read error: %v)", backup, err)
	}
}

func readProxyHandler(t *testing.T, handle http.HandlerFunc, method, path, body string, dest any) {
	t.Helper()
	w := httptest.NewRecorder()
	handle(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("%s %s returned %d: %s", method, path, w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
		t.Fatalf("decode %s %s: %v", method, path, err)
	}
}
