package wifi

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

type Status struct {
	Connected bool   `json:"connected"`
	SSID      string `json:"ssid"`
	IP        string `json:"ip"`
	SignalPct int    `json:"signal_pct"`
	IsHome    bool   `json:"is_home"`
}

type Monitor interface {
	Status(ctx context.Context, homeSSIDs []string) Status
}

// LinuxMonitor inspects wlan0 via iwgetid / nmcli and /proc/net/wireless.
type LinuxMonitor struct {
	iface string
}

func NewLinuxMonitor(iface string) *LinuxMonitor {
	if iface == "" {
		iface = "wlan0"
	}
	return &LinuxMonitor{iface: iface}
}

func (m *LinuxMonitor) Status(ctx context.Context, homeSSIDs []string) Status {
	ssid := detectSSID(ctx, m.iface)
	ip := detectInterfaceIP(m.iface)
	connected := ssid != "" && ip != ""
	return Status{
		Connected: connected,
		SSID:      ssid,
		IP:        ip,
		SignalPct: readSignalPercent(m.iface),
		IsHome:    connected && matchesHomeSSID(ssid, homeSSIDs),
	}
}

func detectSSID(ctx context.Context, iface string) string {
	// Fast path: iwgetid
	if out, err := exec.CommandContext(ctx, "iwgetid", iface, "-r").Output(); err == nil {
		if ssid := strings.TrimSpace(string(out)); ssid != "" {
			return ssid
		}
	}
	// Fallback: NetworkManager (default on Raspberry Pi OS Bookworm+)
	if out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "ACTIVE,SSID", "dev", "wifi").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "yes:") {
				return strings.TrimSpace(strings.TrimPrefix(line, "yes:"))
			}
		}
	}
	return ""
}

func detectInterfaceIP(ifaceName string) string {
	iface, err := net.InterfaceByName(ifaceName)
	if err != nil {
		return firstNonLoopbackIP()
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip != nil && ip.To4() != nil && !ip.IsLoopback() {
			return ip.String()
		}
	}
	return ""
}

func firstNonLoopbackIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok && ipNet.IP.To4() != nil {
				return ipNet.IP.String()
			}
		}
	}
	return ""
}

func readSignalPercent(iface string) int {
	raw, err := os.ReadFile("/proc/net/wireless")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.Contains(line, iface+":") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 3 {
			qStr := strings.TrimSuffix(fields[2], ".")
			if q, err := strconv.Atoi(qStr); err == nil {
				// Linux link quality is typically 0..70
				pct := q * 100 / 70
				if pct > 100 {
					pct = 100
				}
				if pct < 0 {
					pct = 0
				}
				return pct
			}
		}
	}
	return 0
}

func matchesHomeSSID(ssid string, homeSSIDs []string) bool {
	// If no home SSIDs are explicitly configured, treat any connected Wi-Fi as home.
	if len(homeSSIDs) == 0 {
		return ssid != ""
	}
	for _, allowed := range homeSSIDs {
		if strings.EqualFold(strings.TrimSpace(allowed), strings.TrimSpace(ssid)) {
			return true
		}
	}
	return false
}

// MockMonitor simulates home Wi-Fi connectivity for local Windows testing.
type MockMonitor struct {
	mu        sync.RWMutex
	connected bool
	ssid      string
}

func NewMockMonitor(ssid string) *MockMonitor {
	if ssid == "" {
		ssid = "HomeWiFi-5G"
	}
	return &MockMonitor{connected: true, ssid: ssid}
}

func (m *MockMonitor) SetState(connected bool, ssid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.connected = connected
	if ssid != "" {
		m.ssid = ssid
	}
}

func (m *MockMonitor) Status(_ context.Context, homeSSIDs []string) Status {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return Status{
		Connected: m.connected,
		SSID:      m.ssid,
		IP:        "127.0.0.1",
		SignalPct: 92,
		IsHome:    m.connected && matchesHomeSSID(m.ssid, homeSSIDs),
	}
}
