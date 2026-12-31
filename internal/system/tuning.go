package system

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Telemetry struct {
	CPUTempC              float64  `json:"cpu_temp_c"`
	CPUUsagePct           float64  `json:"cpu_usage_pct"`
	RAMUsedMB             float64  `json:"ram_used_mb"`
	RAMTotalMB            float64  `json:"ram_total_mb"`
	RAMUsedPct            float64  `json:"ram_used_pct"`
	GoHeapMB              float64  `json:"go_heap_mb"`
	UDCState              string   `json:"udc_state"` // "configured", "not attached", "suspended", "mock"
	ThrottleHex           string   `json:"throttle_hex,omitempty"`
	UnderVoltageNow       bool     `json:"under_voltage_now"`
	UnderVoltageOccurred  bool     `json:"under_voltage_occurred"`
	ThrottledNow          bool     `json:"throttled_now"`
	ThrottledOccurred     bool     `json:"throttled_occurred"`
	SoftTempLimitNow      bool     `json:"soft_temp_limit_now"`
	SoftTempLimitOccurred bool     `json:"soft_temp_limit_occurred"`
	HealthWarnings        []string `json:"health_warnings,omitempty"`
}

var (
	cpuMu        sync.Mutex
	prevCPUTotal uint64
	prevCPUIdle  uint64
	lastCPUPct   float64
)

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
	_ = exec.CommandContext(ctx, "ip", "link", "set", "usb0", "down").Run()
	_ = exec.CommandContext(ctx, "modprobe", "-r", "g_ether").Run()

	// Power down HDMI to save ~25mA on the Tesla USB port
	_ = exec.CommandContext(ctx, "tvservice", "-o").Run()

	// Cap dirty page cache to 4MB background / 16MB hard limit on 512 MB Pi Zero 2 W
	// to prevent USB Mass Storage I/O stalls (Tesla red-X Dashcam errors) and power-cut loss.
	if os.WriteFile("/proc/sys/vm/dirty_background_bytes", []byte("4194304\n"), 0o644) == nil {
		notes = append(notes, "vm.dirty_background_bytes=4194304")
	}
	if os.WriteFile("/proc/sys/vm/dirty_bytes", []byte("16777216\n"), 0o644) == nil {
		notes = append(notes, "vm.dirty_bytes=16777216")
	}

	// Conservative CPU governor reduces peak current spikes and thermal throttling in glovebox
	if os.WriteFile("/sys/devices/system/cpu/cpufreq/policy0/scaling_governor", []byte("conservative\n"), 0o644) == nil {
		notes = append(notes, "cpufreq=conservative")
	}

	return notes
}

// ReadTelemetry reads live Pi CPU temperature, CPU/RAM utilization, USB Device Controller
// enumeration state, and Raspberry Pi firmware power/thermal throttling flags.
func ReadTelemetry(mockMode bool) Telemetry {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	heapMB := float64(mem.Alloc) / (1024 * 1024)

	if mockMode || runtime.GOOS != "linux" {
		// Realistic Pi Zero 2 W (512 MB RAM) baseline + live Go heap for mock testing
		usedMB := 118.0 + heapMB
		const totalMB = 512.0
		return Telemetry{
			CPUTempC:    44.5,
			CPUUsagePct: 11.4,
			RAMUsedMB:   usedMB,
			RAMTotalMB:  totalMB,
			RAMUsedPct:  (usedMB / totalMB) * 100.0,
			GoHeapMB:    heapMB,
			UDCState:    "configured",
			ThrottleHex: "0x0",
		}
	}

	ramUsed, ramTotal, ramPct := readMemInfoMB()
	t := Telemetry{
		CPUTempC:    readCPUTempC(),
		CPUUsagePct: readCPUUsagePct(),
		RAMUsedMB:   ramUsed,
		RAMTotalMB:  ramTotal,
		RAMUsedPct:  ramPct,
		GoHeapMB:    heapMB,
		UDCState:    readUDCState(),
	}
	if mask, ok := readThrottleMask(); ok {
		DecodeThrottleFlags(mask, &t)
	}
	if t.CPUTempC >= 75 && !t.SoftTempLimitNow && !t.ThrottledNow {
		t.HealthWarnings = append(t.HealthWarnings, "High glovebox CPU temperature ("+strconv.FormatFloat(t.CPUTempC, 'f', 1, 64)+"°C)")
	}
	return t
}

// ParseProcStatCPU parses the first aggregate "cpu ..." line from /proc/stat into (total, idle).
func ParseProcStatCPU(raw string) (uint64, uint64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				return 0, 0, false
			}
			var total, idle uint64
			for i := 1; i < len(fields); i++ {
				v, err := strconv.ParseUint(fields[i], 10, 64)
				if err != nil {
					continue
				}
				total += v
				if i == 4 || i == 5 { // idle + iowait
					idle += v
				}
			}
			return total, idle, total > 0
		}
	}
	return 0, 0, false
}

func readCPUUsagePct() float64 {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	total, idle, ok := ParseProcStatCPU(string(raw))
	if !ok {
		return 0
	}
	cpuMu.Lock()
	defer cpuMu.Unlock()
	if prevCPUTotal > 0 && total > prevCPUTotal {
		dTotal := float64(total - prevCPUTotal)
		dIdle := float64(0)
		if idle >= prevCPUIdle {
			dIdle = float64(idle - prevCPUIdle)
		}
		pct := ((dTotal - dIdle) / dTotal) * 100.0
		if pct < 0 {
			pct = 0
		}
		if pct > 100 {
			pct = 100
		}
		lastCPUPct = pct
	}
	prevCPUTotal = total
	prevCPUIdle = idle
	return lastCPUPct
}

// ParseProcMemInfoMB parses /proc/meminfo into (usedMB, totalMB, usedPercent).
func ParseProcMemInfoMB(raw string) (float64, float64, float64) {
	var totalKB, availKB, freeKB, buffersKB, cachedKB uint64
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(fields[0], ":") {
		case "MemTotal":
			totalKB = val
		case "MemAvailable":
			availKB = val
		case "MemFree":
			freeKB = val
		case "Buffers":
			buffersKB = val
		case "Cached":
			cachedKB = val
		}
	}
	if totalKB == 0 {
		return 0, 0, 0
	}
	if availKB == 0 {
		availKB = freeKB + buffersKB + cachedKB
	}
	if availKB > totalKB {
		availKB = totalKB
	}
	usedKB := totalKB - availKB
	totalMB := float64(totalKB) / 1024.0
	usedMB := float64(usedKB) / 1024.0
	pct := (float64(usedKB) / float64(totalKB)) * 100.0
	return usedMB, totalMB, pct
}

func readMemInfoMB() (float64, float64, float64) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, 0
	}
	return ParseProcMemInfoMB(string(raw))
}

// ParseThrottledMask parses either sysfs hex ("50005", "0x50005") or vcgencmd output ("throttled=0x50005").
func ParseThrottledMask(raw string) (uint32, bool) {
	s := strings.TrimSpace(raw)
	if idx := strings.LastIndex(s, "="); idx >= 0 {
		s = strings.TrimSpace(s[idx+1:])
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if s == "" {
		return 0, false
	}
	val, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, false
	}
	return uint32(val), true
}

// DecodeThrottleFlags decodes the Raspberry Pi firmware get_throttled bitmask into actionable health alerts.
func DecodeThrottleFlags(mask uint32, t *Telemetry) {
	t.ThrottleHex = "0x" + strconv.FormatUint(uint64(mask), 16)
	t.UnderVoltageNow = (mask & 0x1) != 0
	t.ThrottledNow = (mask & (0x2 | 0x4)) != 0
	t.SoftTempLimitNow = (mask & 0x8) != 0
	t.UnderVoltageOccurred = (mask & 0x10000) != 0
	t.ThrottledOccurred = (mask & (0x20000 | 0x40000)) != 0
	t.SoftTempLimitOccurred = (mask & 0x80000) != 0

	switch {
	case t.UnderVoltageNow:
		t.HealthWarnings = append(t.HealthWarnings, "Under-voltage active (<4.63V) — replace your micro-USB data cable with a shorter, thicker cable.")
	case t.UnderVoltageOccurred:
		t.HealthWarnings = append(t.HealthWarnings, "Under-voltage occurred since boot — check your Tesla USB cable or port power.")
	}
	switch {
	case t.ThrottledNow || t.SoftTempLimitNow:
		t.HealthWarnings = append(t.HealthWarnings, "CPU thermal throttling active — glovebox temperature is elevated.")
	case t.ThrottledOccurred || t.SoftTempLimitOccurred:
		t.HealthWarnings = append(t.HealthWarnings, "Thermal throttling occurred earlier this boot.")
	}
}

func readThrottleMask() (uint32, bool) {
	sysPaths := []string{
		"/sys/devices/platform/soc/soc:firmware/get_throttled",
		"/sys/devices/platform/soc/soc:firmware/raspberrypi-hwmon/hwmon/hwmon0/in0_lcrit_alarm",
	}
	if raw, err := os.ReadFile(sysPaths[0]); err == nil {
		if m, ok := ParseThrottledMask(string(raw)); ok {
			return m, true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "vcgencmd", "get_throttled").CombinedOutput(); err == nil {
		return ParseThrottledMask(string(out))
	}
	return 0, false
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
