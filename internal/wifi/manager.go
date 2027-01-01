package wifi

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

type SetupState struct {
	Active          bool          `json:"active"`
	HotspotSSID     string        `json:"hotspot_ssid"`
	HotspotIP       string        `json:"hotspot_ip"`
	Provisioned     bool          `json:"provisioned"`
	Connecting      bool          `json:"connecting"`
	TargetSSID      string        `json:"target_ssid,omitempty"`
	LastError       string        `json:"last_error,omitempty"`
	CurrentWiFi     Status        `json:"current_wifi"`
	ScannedNetworks []NetworkInfo `json:"scanned_networks"`
}

// DefaultResetTriggerPaths are checked on boot: creating an empty file at either path
// on the SD card's boot partition resets Wi-Fi provisioning and re-opens the setup hotspot.
var DefaultResetTriggerPaths = []string{
	"/boot/firmware/sentryvault-reset-wifi",
	"/boot/sentryvault-reset-wifi",
}

// Manager orchestrates first-boot Wi-Fi setup hotspot, captive portal state,
// and safe handover to home Wi-Fi with automatic rollback on failure.
type Manager struct {
	store        *config.Store
	monitor      Monitor
	provisioner  Provisioner
	logger       *logging.RingLogger
	resetPaths   []string
	handoverWait time.Duration
	verifyWait   time.Duration

	mu              sync.RWMutex
	opMu            sync.Mutex // serializes radio operations (Rescan vs handover vs hotspot start/stop)
	hotspotActive   bool
	connecting      bool
	targetSSID      string
	lastError       string
	scannedNetworks []NetworkInfo
}

func NewManager(store *config.Store, monitor Monitor, provisioner Provisioner, logger *logging.RingLogger) *Manager {
	return &Manager{
		store:        store,
		monitor:      monitor,
		provisioner:  provisioner,
		logger:       logger,
		resetPaths:   DefaultResetTriggerPaths,
		handoverWait: 1500 * time.Millisecond,
		verifyWait:   20 * time.Second,
	}
}

func (m *Manager) logInfo(format string, args ...any) {
	if m.logger != nil {
		m.logger.Info("wifi-setup", format, args...)
	}
}

func (m *Manager) logWarn(format string, args ...any) {
	if m.logger != nil {
		m.logger.Warn("wifi-setup", format, args...)
	}
}

func (m *Manager) State(ctx context.Context) SetupState {
	cfg := m.store.Get()
	cur := m.monitor.Status(ctx, cfg.WiFi.HomeSSIDs)

	m.mu.RLock()
	defer m.mu.RUnlock()

	nets := make([]NetworkInfo, len(m.scannedNetworks))
	copy(nets, m.scannedNetworks)

	hotspotSSID := cfg.WiFi.HotspotSSID
	if hotspotSSID == "" {
		hotspotSSID = "SentryVault-Setup"
	}
	hotspotIP := cfg.WiFi.HotspotIP
	if hotspotIP == "" {
		hotspotIP = "192.168.4.1"
	}

	return SetupState{
		Active:          m.hotspotActive,
		HotspotSSID:     hotspotSSID,
		HotspotIP:       hotspotIP,
		Provisioned:     cfg.WiFi.Provisioned,
		Connecting:      m.connecting,
		TargetSSID:      m.targetSSID,
		LastError:       m.lastError,
		CurrentWiFi:     cur,
		ScannedNetworks: nets,
	}
}

func (m *Manager) IsHotspotActive() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.hotspotActive
}

// CheckResetTrigger checks whether the user placed a recovery trigger file on the SD boot partition.
func (m *Manager) CheckResetTrigger() bool {
	for _, p := range m.resetPaths {
		if _, err := os.Stat(p); err == nil {
			_ = os.Remove(p)
			m.logInfo("Detected Wi-Fi reset trigger file %s — clearing provisioned flag", p)
			cfg := m.store.Get()
			cfg.WiFi.Provisioned = false
			_ = m.store.Update(cfg)
			return true
		}
	}
	return false
}

// EnsureBootConnectivity runs once at startup:
//   - If a reset trigger file is present, immediately opens the setup hotspot.
//   - If already provisioned, stays quiet (never broadcasts a hotspot while driving away from home).
//   - If unprovisioned, waits briefly for pre-configured Wi-Fi; if still offline, scans and starts the setup hotspot.
func (m *Manager) EnsureBootConnectivity(ctx context.Context) {
	reset := m.CheckResetTrigger()
	cfg := m.store.Get()

	if reset {
		if err := m.StartHotspot(ctx); err != nil {
			m.logWarn("Failed to start recovery hotspot: %v", err)
		}
		return
	}

	if cfg.WiFi.Provisioned {
		m.logInfo("Wi-Fi already provisioned (Home SSIDs: %v)", cfg.WiFi.HomeSSIDs)
		return
	}

	// Unprovisioned first boot: wait briefly in case Wi-Fi was pre-configured in Pi Imager
	waitSec := cfg.WiFi.BootWaitSec
	if waitSec < 0 {
		waitSec = 0
	}
	if cfg.Device.MockMode {
		waitSec = 0
	}

	hotspotSSID := cfg.WiFi.HotspotSSID
	if hotspotSSID == "" {
		hotspotSSID = "SentryVault-Setup"
	}
	hotspotIP := cfg.WiFi.HotspotIP
	if hotspotIP == "" {
		hotspotIP = "192.168.4.1"
	}

	deadline := time.Now().Add(time.Duration(waitSec) * time.Second)
	for {
		st := m.monitor.Status(ctx, cfg.WiFi.HomeSSIDs)
		if st.Connected && st.SSID != "" &&
			!m.IsHotspotActive() &&
			!strings.EqualFold(strings.TrimSpace(st.SSID), hotspotSSID) &&
			st.IP != hotspotIP {
			m.logInfo("Connected to pre-configured Wi-Fi %q (%s) — marking provisioned", st.SSID, st.IP)
			cfg.WiFi.Provisioned = true
			if !containsFold(cfg.WiFi.HomeSSIDs, st.SSID) {
				cfg.WiFi.HomeSSIDs = append(cfg.WiFi.HomeSSIDs, st.SSID)
			}
			_ = m.store.Update(cfg)
			return
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}

	m.logInfo("No Wi-Fi connection detected on unprovisioned device — launching setup hotspot")
	if err := m.StartHotspot(ctx); err != nil {
		m.logWarn("Failed to start setup hotspot: %v", err)
	}
}

// StartHotspot scans nearby Wi-Fi networks (before radio switches to AP mode) and brings up the setup AP.
func (m *Manager) StartHotspot(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	return m.startHotspotLocked(ctx)
}

func (m *Manager) startHotspotLocked(ctx context.Context) error {
	cfg := m.store.Get()
	if nets, err := m.provisioner.ScanNetworks(ctx); err == nil && len(nets) > 0 {
		m.mu.Lock()
		m.scannedNetworks = nets
		m.mu.Unlock()
	}

	ssid := cfg.WiFi.HotspotSSID
	if ssid == "" {
		ssid = "SentryVault-Setup"
	}
	ip := cfg.WiFi.HotspotIP
	if ip == "" {
		ip = "192.168.4.1"
	}

	if err := m.provisioner.StartHotspot(ctx, ssid, cfg.WiFi.HotspotPassword, ip); err != nil {
		return err
	}

	m.mu.Lock()
	m.hotspotActive = true
	m.mu.Unlock()
	m.logInfo("Setup hotspot %q active on http://%s", ssid, ip)
	return nil
}

func (m *Manager) StopHotspot(ctx context.Context) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	if err := m.provisioner.StopHotspot(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	m.hotspotActive = false
	m.mu.Unlock()
	m.logInfo("Setup hotspot stopped")
	return nil
}

// Rescan scans nearby Wi-Fi networks. If the hotspot is currently active on a real Pi,
// it briefly drops the AP to scan cleanly and restarts it.
func (m *Manager) Rescan(ctx context.Context) ([]NetworkInfo, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	wasActive := m.IsHotspotActive()
	cfg := m.store.Get()

	if wasActive && !cfg.Device.MockMode {
		_ = m.provisioner.StopHotspot(ctx)
		time.Sleep(1 * time.Second)
	}

	nets, err := m.provisioner.ScanNetworks(ctx)
	if err == nil {
		m.mu.Lock()
		m.scannedNetworks = nets
		m.mu.Unlock()
	}

	if wasActive && !cfg.Device.MockMode {
		_ = m.provisioner.StartHotspot(ctx, cfg.WiFi.HotspotSSID, cfg.WiFi.HotspotPassword, cfg.WiFi.HotspotIP)
	}
	return nets, err
}

// ConnectAsync initiates switching from the setup hotspot (or current Wi-Fi) to the user's home Wi-Fi.
// It waits briefly so the caller's HTTP response completes, attempts connection, and automatically
// falls back to the setup hotspot if connection fails (e.g. wrong password).
func (m *Manager) ConnectAsync(ssid, password string) error {
	ssid = strings.TrimSpace(ssid)
	if err := ValidateSSID(ssid); err != nil {
		return err
	}
	if err := ValidatePassphrase(password); err != nil {
		return err
	}

	m.mu.Lock()
	if m.connecting {
		m.mu.Unlock()
		return errors.New("already attempting a Wi-Fi connection")
	}
	m.connecting = true
	m.targetSSID = ssid
	m.lastError = ""
	m.mu.Unlock()

	go m.runHandover(ssid, password)
	return nil
}

func (m *Manager) runHandover(ssid, password string) {
	defer func() {
		m.mu.Lock()
		m.connecting = false
		m.mu.Unlock()
	}()

	time.Sleep(m.handoverWait)

	m.opMu.Lock()
	defer m.opMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cfg := m.store.Get()
	m.logInfo("Handover: stopping hotspot and connecting to home Wi-Fi %q...", ssid)
	_ = m.provisioner.StopHotspot(ctx)
	m.mu.Lock()
	m.hotspotActive = false
	m.mu.Unlock()

	// Give the Broadcom Wi-Fi driver time to settle back into STA mode on real Pi hardware
	if !cfg.Device.MockMode {
		time.Sleep(2 * time.Second)
	}

	if err := m.provisioner.ConnectWiFi(ctx, ssid, password); err != nil {
		m.rollbackToHotspotLocked("Could not connect to " + ssid + ": " + err.Error())
		return
	}

	// Verify we actually received an IP on the target SSID
	deadline := time.Now().Add(m.verifyWait)
	for {
		st := m.monitor.Status(ctx, []string{ssid})
		if st.Connected && strings.EqualFold(st.SSID, ssid) && st.IP != "" {
			cfg := m.store.Get()
			cfg.WiFi.Provisioned = true
			if !containsFold(cfg.WiFi.HomeSSIDs, ssid) {
				cfg.WiFi.HomeSSIDs = append(cfg.WiFi.HomeSSIDs, ssid)
			}
			_ = m.store.Update(cfg)

			m.mu.Lock()
			m.lastError = ""
			m.targetSSID = ""
			m.mu.Unlock()
			m.logInfo("Connected to home Wi-Fi %q (%s)! Dashboard available on home network.", ssid, st.IP)
			return
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(1500 * time.Millisecond)
	}

	m.rollbackToHotspotLocked("Timed out waiting for IP address on " + ssid + ". Please check your password and try again.")
}

func (m *Manager) rollbackToHotspotLocked(reason string) {
	m.logWarn("Wi-Fi handover failed (%s) — rolling back to setup hotspot", reason)
	m.mu.Lock()
	m.lastError = reason
	m.mu.Unlock()

	// Always use a fresh context so an expired handover timeout cannot prevent AP rollback
	rollbackCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if err := m.startHotspotLocked(rollbackCtx); err != nil {
		m.logWarn("Failed to re-enable setup hotspot after rollback: %v", err)
	}
}

func containsFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}
