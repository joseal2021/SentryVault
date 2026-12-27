package system

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type Telemetry struct {
	CPUTempC float64 `json:"cpu_temp_c"`
	UDCState string  `json:"udc_state"` // "configured", "not attached", "suspended", "mock"
}

type LEDPattern string

const (
	LEDRecording LEDPattern = "recording" // slow blink (900/100ms)
	LEDSyncing   LEDPattern = "syncing"   // fast blink (150/50ms)
	LEDIdle      LEDPattern = "idle"      // heartbeat
)

// ApplyPiZero2WTuning applies kernel VM, CPU governor, HDMI power-off, and boot g_ether
// cleanup optimizations proven on Raspberry Pi Zero 2 W inside hot Tesla gloveboxes.
func ApplyPiZero2WTuning(ctx context.Context) []string {
	if runtime.GOOS != "linux" {
		return nil
	}
	var notes []string

	// Unload boot-time g_ether placeholder before ConfigFS mass storage gadget attaches
	_ = exec.CommandContext(ctx, "modprobe", "-r", "g_ether").Run()

	// Power down HDMI to save ~25mA on the Tesla USB port
	_ = exec.CommandContext(ctx, "tvservice", "-o").Run()

	// Flush dirty pages continuously in 64KB chunks instead of buffering tens of MB,
	// preventing USB Mass Storage I/O stalls (Tesla red-X Dashcam errors) and power-cut loss.
	if os.WriteFile("/proc/sys/vm/dirty_background_bytes", []byte("65536\n"), 0o644) == nil {
		notes = append(notes, "vm.dirty_background_bytes=65536")
	}
	if os.WriteFile("/proc/sys/vm/dirty_ratio", []byte("80\n"), 0o644) == nil {
		notes = append(notes, "vm.dirty_ratio=80")
	}

	// Conservative CPU governor reduces peak current spikes and thermal throttling in glovebox
	if os.WriteFile("/sys/devices/system/cpu/cpufreq/policy0/scaling_governor", []byte("conservative\n"), 0o644) == nil {
		notes = append(notes, "cpufreq=conservative")
	}

	return notes
}

// ReadTelemetry reads live Pi CPU temperature and USB Device Controller enumeration state.
func ReadTelemetry(mockMode bool) Telemetry {
	if mockMode || runtime.GOOS != "linux" {
		return Telemetry{
			CPUTempC: 44.5,
			UDCState: "configured",
		}
	}
	return Telemetry{
		CPUTempC: readCPUTempC(),
		UDCState: readUDCState(),
	}
}

func readCPUTempC() float64 {
	raw, err := os.ReadFile("/sys/class/thermal/thermal_zone0/temp")
	if err != nil {
		return 0
	}
	milli, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0
	}
	return float64(milli) / 1000.0
}

func readUDCState() string {
	entries, err := os.ReadDir("/sys/class/udc")
	if err != nil {
		return "unknown"
	}
	for _, e := range entries {
		p := filepath.Join("/sys/class/udc", e.Name(), "state")
		if raw, err := os.ReadFile(p); err == nil {
			s := strings.TrimSpace(string(raw))
			if s != "" {
				return s
			}
		}
	}
	return "unavailable"
}

// SetStatusLED configures the Pi's onboard ACT LED using zero-CPU Linux kernel LED triggers.
func SetStatusLED(pattern LEDPattern) {
	if runtime.GOOS != "linux" {
		return
	}
	ledDir := findActLEDDir()
	if ledDir == "" {
		return
	}
	switch pattern {
	case LEDRecording:
		_ = exec.Command("modprobe", "ledtrig-timer").Run()
		_ = os.WriteFile(filepath.Join(ledDir, "trigger"), []byte("timer\n"), 0o644)
		_ = os.WriteFile(filepath.Join(ledDir, "delay_on"), []byte("100\n"), 0o644)
		_ = os.WriteFile(filepath.Join(ledDir, "delay_off"), []byte("900\n"), 0o644)
	case LEDSyncing:
		_ = exec.Command("modprobe", "ledtrig-timer").Run()
		_ = os.WriteFile(filepath.Join(ledDir, "trigger"), []byte("timer\n"), 0o644)
		_ = os.WriteFile(filepath.Join(ledDir, "delay_on"), []byte("150\n"), 0o644)
		_ = os.WriteFile(filepath.Join(ledDir, "delay_off"), []byte("50\n"), 0o644)
	case LEDIdle:
		_ = exec.Command("modprobe", "ledtrig-heartbeat").Run()
		_ = os.WriteFile(filepath.Join(ledDir, "trigger"), []byte("heartbeat\n"), 0o644)
	}
}

func findActLEDDir() string {
	candidates := []string{
		"/sys/class/leds/ACT",
		"/sys/class/leds/led0",
	}
	for _, c := range candidates {
		if _, err := os.Stat(filepath.Join(c, "trigger")); err == nil {
			return c
		}
	}
	return ""
}

// SyncClockBestEffort nudges NTP clock synchronization when Wi-Fi connects so TLS/OAuth
// does not fail on a Pi Zero 2 W (which lacks a battery-backed RTC).
func SyncClockBestEffort(ctx context.Context) {
	if runtime.GOOS != "linux" {
		return
	}
	c, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if exec.CommandContext(c, "sntp", "-S", "time.google.com").Run() == nil {
		return
	}
	_ = exec.CommandContext(c, "timedatectl", "set-ntp", "true").Run()
}
