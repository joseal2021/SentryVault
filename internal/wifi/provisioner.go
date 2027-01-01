package wifi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const hotspotConnName = "sentryvault-ap"

var validIfaceRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,31}$`)

// ValidateSSID checks IEEE 802.11 SSID constraints (1..32 bytes, no control characters).
func ValidateSSID(ssid string) error {
	if len(ssid) == 0 || len(ssid) > 32 {
		return errors.New("Wi-Fi SSID must be between 1 and 32 bytes")
	}
	for i := 0; i < len(ssid); i++ {
		if ssid[i] < 0x20 || ssid[i] == 0x7f {
			return errors.New("Wi-Fi SSID must not contain control characters")
		}
	}
	return nil
}

// ValidateIface checks that a Linux wireless interface name is safe to pass to nmcli.
func ValidateIface(iface string) error {
	if !validIfaceRe.MatchString(iface) {
		return fmt.Errorf("invalid Wi-Fi interface name %q", iface)
	}
	return nil
}

// ValidateIPv4 checks that a hotspot gateway IP is a valid IPv4 address.
func ValidateIPv4(ip string) error {
	parsed := net.ParseIP(strings.TrimSpace(ip))
	if parsed == nil || parsed.To4() == nil {
		return fmt.Errorf("invalid hotspot IPv4 address %q", ip)
	}
	return nil
}

// ValidatePassphrase checks optional WPA2 passphrase safety (empty or 8..63 printable chars).
func ValidatePassphrase(pass string) error {
	if pass == "" {
		return nil
	}
	if len(pass) < 8 || len(pass) > 63 {
		return errors.New("Wi-Fi password must be 8 to 63 characters (or empty for open networks)")
	}
	for i := 0; i < len(pass); i++ {
		if pass[i] < 0x20 || pass[i] == 0x7f {
			return errors.New("Wi-Fi password must not contain control characters")
		}
	}
	return nil
}

type NetworkInfo struct {
	SSID      string `json:"ssid"`
	SignalPct int    `json:"signal_pct"`
	Security  string `json:"security"`
	InUse     bool   `json:"in_use"`
}

// Provisioner manages Wi-Fi scanning, AP hotspot setup, and joining home Wi-Fi networks.
type Provisioner interface {
	ScanNetworks(ctx context.Context) ([]NetworkInfo, error)
	StartHotspot(ctx context.Context, ssid, password, ip string) error
	StopHotspot(ctx context.Context) error
	ConnectWiFi(ctx context.Context, ssid, password string) error
	IsHotspotActive(ctx context.Context) bool
}

// LinuxProvisioner uses NetworkManager (`nmcli`), the default on Raspberry Pi OS Bookworm+.
type LinuxProvisioner struct {
	iface string
}

func NewLinuxProvisioner(iface string) *LinuxProvisioner {
	if iface == "" {
		iface = "wlan0"
	}
	return &LinuxProvisioner{iface: iface}
}

func (p *LinuxProvisioner) ScanNetworks(ctx context.Context) ([]NetworkInfo, error) {
	out, err := exec.CommandContext(ctx,
		"nmcli", "-t", "-f", "SSID,SIGNAL,SECURITY,ACTIVE", "dev", "wifi", "list",
		"ifname", p.iface, "--rescan", "yes",
	).Output()
	if err != nil {
		// Retry without --rescan in case radio is busy
		out, err = exec.CommandContext(ctx,
			"nmcli", "-t", "-f", "SSID,SIGNAL,SECURITY,ACTIVE", "dev", "wifi", "list",
			"ifname", p.iface,
		).Output()
		if err != nil {
			return nil, fmt.Errorf("nmcli wifi scan failed: %w", err)
		}
	}
	return ParseNmcliScan(string(out)), nil
}

// ParseNmcliScan parses `nmcli -t -f SSID,SIGNAL,SECURITY,ACTIVE dev wifi list` output,
// deduplicating SSIDs by strongest signal and sorting strongest-first.
func ParseNmcliScan(raw string) []NetworkInfo {
	bySSID := make(map[string]NetworkInfo)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := splitNmcliEscaped(line)
		if len(fields) < 4 {
			continue
		}
		ssid := strings.TrimSpace(fields[0])
		if ssid == "" || ssid == "--" {
			continue
		}
		sig, _ := strconv.Atoi(strings.TrimSpace(fields[1]))
		sec := strings.TrimSpace(fields[2])
		if sec == "" || sec == "--" {
			sec = "Open"
		}
		inUse := strings.EqualFold(strings.TrimSpace(fields[3]), "yes")

		prev, exists := bySSID[ssid]
		if !exists || sig > prev.SignalPct || inUse {
			bySSID[ssid] = NetworkInfo{
				SSID:      ssid,
				SignalPct: sig,
				Security:  sec,
				InUse:     inUse || prev.InUse,
			}
		}
	}

	out := make([]NetworkInfo, 0, len(bySSID))
	for _, n := range bySSID {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SignalPct != out[j].SignalPct {
			return out[i].SignalPct > out[j].SignalPct
		}
		return out[i].SSID < out[j].SSID
	})
	return out
}

func splitNmcliEscaped(line string) []string {
	var parts []string
	var cur strings.Builder
	escaped := false
	for _, r := range line {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if r == '\\' {
			escaped = true
			continue
		}
		if r == ':' {
			parts = append(parts, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteRune(r)
	}
	parts = append(parts, cur.String())
	return parts
}

func (p *LinuxProvisioner) StartHotspot(ctx context.Context, ssid, password, ip string) error {
	if ssid == "" {
		ssid = "SentryVault-Setup"
	}
	if ip == "" {
		ip = "192.168.4.1"
	}
	if err := ValidateIface(p.iface); err != nil {
		return err
	}
	if err := ValidateSSID(ssid); err != nil {
		return err
	}
	if err := ValidatePassphrase(password); err != nil {
		return err
	}
	if err := ValidateIPv4(ip); err != nil {
		return err
	}

	// Remove stale AP profile if any
	_ = exec.CommandContext(ctx, "nmcli", "con", "delete", "id", hotspotConnName).Run()

	addArgs := []string{
		"con", "add",
		"type", "wifi",
		"ifname", p.iface,
		"con-name", hotspotConnName,
		"autoconnect", "no",
		"ssid", ssid,
	}
	if out, err := exec.CommandContext(ctx, "nmcli", addArgs...).CombinedOutput(); err != nil {
		return fmt.Errorf("create hotspot profile: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	modArgs := []string{
		"con", "modify", "id", hotspotConnName,
		"802-11-wireless.mode", "ap",
		"802-11-wireless.band", "bg",
		"ipv4.method", "shared",
		"ipv4.addresses", strings.TrimSpace(ip) + "/24",
		"ipv6.method", "disabled",
	}
	if password != "" {
		modArgs = append(modArgs,
			"wifi-sec.key-mgmt", "wpa-psk",
			"wifi-sec.proto", "rsn",
			"wifi-sec.pairwise", "ccmp",
			"wifi-sec.group", "ccmp",
			"wifi-sec.psk", password,
		)
	}
	if out, err := exec.CommandContext(ctx, "nmcli", modArgs...).CombinedOutput(); err != nil {
		return fmt.Errorf("configure hotspot profile: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	if out, err := exec.CommandContext(ctx, "nmcli", "con", "up", "id", hotspotConnName).CombinedOutput(); err != nil {
		return fmt.Errorf("start hotspot: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (p *LinuxProvisioner) StopHotspot(ctx context.Context) error {
	_ = exec.CommandContext(ctx, "nmcli", "con", "down", "id", hotspotConnName).Run()
	_ = exec.CommandContext(ctx, "nmcli", "con", "delete", "id", hotspotConnName).Run()
	return nil
}

func (p *LinuxProvisioner) ConnectWiFi(ctx context.Context, ssid, password string) error {
	ssid = strings.TrimSpace(ssid)
	if err := ValidateIface(p.iface); err != nil {
		return err
	}
	if err := ValidateSSID(ssid); err != nil {
		return err
	}
	if err := ValidatePassphrase(password); err != nil {
		return err
	}

	// Trigger a fresh scan so NetworkManager sees the target SSID immediately after AP teardown
	_ = exec.CommandContext(ctx, "nmcli", "dev", "wifi", "rescan", "ifname", p.iface).Run()

	// Remove any older saved profile with the same SSID name so updated passwords take effect cleanly.
	// Using "id <ssid>" ensures SSIDs starting with '-' are never parsed as nmcli flags.
	_ = exec.CommandContext(ctx, "nmcli", "con", "delete", "id", ssid).Run()

	args := []string{"dev", "wifi", "connect"}
	if strings.HasPrefix(ssid, "-") {
		args = append(args, "--")
	}
	args = append(args, ssid, "ifname", p.iface)
	if password != "" {
		args = append(args, "password", password)
	}

	out, err := exec.CommandContext(ctx, "nmcli", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("connect to %q failed: %w (%s)", ssid, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (p *LinuxProvisioner) IsHotspotActive(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "NAME", "con", "show", "--active").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == hotspotConnName {
			return true
		}
	}
	return false
}

// MockProvisioner simulates AP setup, Wi-Fi scanning, and joining home Wi-Fi on Windows/dev hosts.
type MockProvisioner struct {
	mu       sync.Mutex
	monitor  *MockMonitor
	active   bool
	networks []NetworkInfo
	failPass string // if password equals failPass, simulates auth error for testing rollback
}

func NewMockProvisioner(monitor *MockMonitor) *MockProvisioner {
	return &MockProvisioner{
		monitor: monitor,
		networks: []NetworkInfo{
			{SSID: "HomeWiFi-5G", SignalPct: 92, Security: "WPA2", InUse: true},
			{SSID: "GarageMesh", SignalPct: 78, Security: "WPA2 WPA3"},
			{SSID: "GuestNetwork", SignalPct: 54, Security: "Open"},
		},
		failPass: "wrong-password",
	}
}

func (m *MockProvisioner) ScanNetworks(_ context.Context) ([]NetworkInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]NetworkInfo, len(m.networks))
	copy(cp, m.networks)
	return cp, nil
}

func (m *MockProvisioner) StartHotspot(_ context.Context, _, _, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.active = true
	return nil
}

func (m *MockProvisioner) StopHotspot(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.active = false
	return nil
}

func (m *MockProvisioner) ConnectWiFi(_ context.Context, ssid, password string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failPass != "" && password == m.failPass {
		return errors.New("authentication failed: invalid Wi-Fi password")
	}
	m.active = false
	if m.monitor != nil {
		m.monitor.SetState(true, ssid)
	}
	return nil
}

func (m *MockProvisioner) IsHotspotActive(_ context.Context) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}
