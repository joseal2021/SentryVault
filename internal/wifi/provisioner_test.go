package wifi

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

func TestParseNmcliScan(t *testing.T) {
	raw := `Home\:WiFi:82:WPA2:yes
Home\:WiFi:60:WPA2:no
:90:WPA2:no
CafeGuest:45:--:no
Neighbor5G:95:WPA2 WPA3:no
`
	nets := ParseNmcliScan(raw)
	if len(nets) != 3 {
		t.Fatalf("expected 3 deduplicated networks, got %d: %+v", len(nets), nets)
	}
	if nets[0].SSID != "Neighbor5G" || nets[0].SignalPct != 95 {
		t.Fatalf("expected strongest network first, got %+v", nets[0])
	}
	if nets[1].SSID != "Home:WiFi" || !nets[1].InUse || nets[1].SignalPct != 82 {
		t.Fatalf("expected escaped colon SSID unescaped and strongest signal kept, got %+v", nets[1])
	}
	if nets[2].SSID != "CafeGuest" || nets[2].Security != "Open" {
		t.Fatalf("expected open security normalized, got %+v", nets[2])
	}
}

func TestManagerFirstBootHandoverAndRollback(t *testing.T) {
	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true
	defaults.WiFi.BootWaitSec = 0

	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}

	mon := NewMockMonitor("")
	mon.SetState(false, "")
	prov := NewMockProvisioner(mon)
	mgr := NewManager(store, mon, prov, logging.NewRingLogger(50, io.Discard))
	mgr.handoverWait = 10 * time.Millisecond
	mgr.verifyWait = 200 * time.Millisecond
	mgr.resetPaths = []string{filepath.Join(dir, "sentryvault-reset-wifi")}

	// 1. Unprovisioned & offline -> should start setup hotspot and cache scan results
	mgr.EnsureBootConnectivity(context.Background())
	st := mgr.State(context.Background())
	if !st.Active {
		t.Fatalf("expected setup hotspot active on unprovisioned offline boot")
	}
	if len(st.ScannedNetworks) == 0 {
		t.Fatalf("expected cached nearby Wi-Fi scan results")
	}

	// 2. Wrong password -> must automatically roll back to setup hotspot with error
	if err := mgr.ConnectAsync("HomeWiFi-5G", "wrong-password"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	st = mgr.State(context.Background())
	if !st.Active || st.LastError == "" {
		t.Fatalf("expected rollback to hotspot with error on bad password, got %+v", st)
	}

	// 3. Valid password -> joins home Wi-Fi, marks Provisioned=true, stops hotspot
	if err := mgr.ConnectAsync("HomeWiFi-5G", "correct-password"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	st = mgr.State(context.Background())
	if st.Active || !st.Provisioned || st.CurrentWiFi.SSID != "HomeWiFi-5G" {
		t.Fatalf("expected provisioned on HomeWiFi-5G with hotspot off, got %+v", st)
	}

	// 4. Recovery trigger file resets Provisioned and re-opens hotspot
	if err := os.WriteFile(mgr.resetPaths[0], []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.EnsureBootConnectivity(context.Background())
	st = mgr.State(context.Background())
	if !st.Active || st.Provisioned {
		t.Fatalf("expected reset trigger to reopen hotspot and clear Provisioned, got %+v", st)
	}
}

func TestHotspotSSIDNeverTreatedAsHome(t *testing.T) {
	if matchesHomeSSID("SentryVault-Setup", nil) {
		t.Fatalf("SentryVault-Setup must never match home Wi-Fi when homeSSIDs is empty")
	}
	if matchesHomeSSID("sentryvault-setup", []string{"SentryVault-Setup"}) {
		t.Fatalf("SentryVault-Setup must never match home Wi-Fi even if listed")
	}
	if !matchesHomeSSID("MyHome5G", nil) {
		t.Fatalf("expected normal SSID to match when homeSSIDs is empty")
	}

	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true
	defaults.WiFi.BootWaitSec = 0
	defaults.WiFi.HotspotSSID = "SentryVault-Setup"
	defaults.WiFi.HotspotIP = "192.168.4.1"

	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}

	mon := NewMockMonitor("SentryVault-Setup")
	prov := NewMockProvisioner(mon)
	mgr := NewManager(store, mon, prov, logging.NewRingLogger(50, io.Discard))
	mgr.EnsureBootConnectivity(context.Background())

	cfg := store.Get()
	if cfg.WiFi.Provisioned {
		t.Fatalf("device must NOT mark Provisioned=true while connected to hotspot SSID %q", mon.ssid)
	}
	if !mgr.IsHotspotActive() {
		t.Fatalf("expected setup hotspot launched when only hotspot SSID was seen")
	}
}

func TestWiFiInputValidators(t *testing.T) {
	if err := ValidateSSID("HomeWiFi-5G"); err != nil {
		t.Fatalf("valid SSID rejected: %v", err)
	}
	for _, bad := range []string{"", "bad\nssid", "bad\x00ssid", "123456789012345678901234567890123"} {
		if err := ValidateSSID(bad); err == nil {
			t.Fatalf("expected invalid SSID %q rejected", bad)
		}
	}
	if err := ValidateIface("wlan0"); err != nil {
		t.Fatalf("valid iface rejected: %v", err)
	}
	for _, bad := range []string{"", "-wlan0", "wlan0;id", "wlan0\n"} {
		if err := ValidateIface(bad); err == nil {
			t.Fatalf("expected invalid iface %q rejected", bad)
		}
	}
	if err := ValidateIPv4("192.168.4.1"); err != nil {
		t.Fatalf("valid IPv4 rejected: %v", err)
	}
	for _, bad := range []string{"", "not-an-ip", "::1", "192.168.4.1/24"} {
		if err := ValidateIPv4(bad); err == nil {
			t.Fatalf("expected invalid IPv4 %q rejected", bad)
		}
	}
	if err := ValidatePassphrase(""); err != nil {
		t.Fatalf("empty passphrase (open) should be allowed: %v", err)
	}
	if err := ValidatePassphrase("short"); err == nil {
		t.Fatal("expected short passphrase rejected")
	}
	if err := ValidatePassphrase("validpass\ninjected"); err == nil {
		t.Fatal("expected newline in passphrase rejected")
	}
}
