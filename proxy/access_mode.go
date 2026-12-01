package proxy

import (
	"net"
	"net/http"
	"strconv"
	"strings"

	json "github.com/goccy/go-json"
)

const (
	ProxyAccessLocal = "local"
	ProxyAccessLAN   = "lan"
	proxyAccessKey   = "proxy_access_mode"
)

func (s *Server) proxyAccessMode() string {
	value, err := s.db.GetSetting(proxyAccessKey)
	if err != nil || value != ProxyAccessLAN {
		return ProxyAccessLocal
	}
	return ProxyAccessLAN
}

func (s *Server) proxyDisplayHost() string {
	return proxyDisplayHost(s.activeProxyBindHost())
}

func (s *Server) activeProxyBindHost() string {
	s.serverMu.Lock()
	defer s.serverMu.Unlock()
	if s.mitmServer == nil {
		return ""
	}
	host, _, _ := net.SplitHostPort(s.mitmServer.Addr)
	return host
}

func proxyAccessModeForHost(bindHost string) string {
	switch bindHost {
	case "0.0.0.0":
		return ProxyAccessLAN
	case "127.0.0.1":
		return ProxyAccessLocal
	}
	return ""
}

func proxyDisplayHost(bindHost string) string {
	if bindHost == "0.0.0.0" {
		if ip := firstLANIPv4(); ip != "" {
			return ip
		}
		return "127.0.0.1"
	}
	return bindHost
}

func proxyHTTPURL(host string, port int) string {
	if host == "" {
		return ""
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func (s *Server) proxyBindHost() string {
	if s.proxyAccessMode() == ProxyAccessLAN {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

func (s *Server) handleProxyAccessMode(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, PUT, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.writeProxyAccessMode(w)
	case http.MethodPut:
		var body struct {
			Mode string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid json"})
			return
		}
		mode := strings.TrimSpace(body.Mode)
		if mode != ProxyAccessLocal && mode != ProxyAccessLAN {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "mode must be local or lan"})
			return
		}
		if err := s.db.SetSetting(proxyAccessKey, mode); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		s.writeProxyAccessMode(w)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *Server) writeProxyAccessMode(w http.ResponseWriter) {
	bindHost := s.activeProxyBindHost()
	activeMode := proxyAccessModeForHost(bindHost)
	host := proxyDisplayHost(bindHost)
	mode := s.proxyAccessMode()
	json.NewEncoder(w).Encode(map[string]any{
		"mode":             mode,
		"lan":              mode == ProxyAccessLAN,
		"active_mode":      activeMode,
		"restart_required": activeMode != "" && activeMode != mode,
		"bind_host":        bindHost,
		"host":             host,
		"proxy_url":        proxyHTTPURL(host, s.cfg.Proxy.Port),
	})
}

func firstLANIPv4() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch v := addr.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			ip = ip.To4()
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			return ip.String()
		}
	}
	return ""
}
