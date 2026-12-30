package system

import (
	"strings"
	"testing"
)

func TestParseAndDecodeThrottledMask(t *testing.T) {
	mask, ok := ParseThrottledMask("throttled=0x50005\n")
	if !ok || mask != 0x50005 {
		t.Fatalf("expected 0x50005, got 0x%x ok=%v", mask, ok)
	}

	var tel Telemetry
	DecodeThrottleFlags(mask, &tel)
	if !tel.UnderVoltageNow || !tel.UnderVoltageOccurred || !tel.ThrottledNow || !tel.ThrottledOccurred {
		t.Fatalf("unexpected decoded flags: %+v", tel)
	}
	if len(tel.HealthWarnings) < 2 {
		t.Fatalf("expected undervoltage and thermal warnings, got %+v", tel.HealthWarnings)
	}
	if !strings.Contains(tel.HealthWarnings[0], "Under-voltage") {
		t.Fatalf("unexpected warning: %q", tel.HealthWarnings[0])
	}

	mask0, ok0 := ParseThrottledMask("0x0")
	if !ok0 || mask0 != 0 {
		t.Fatalf("expected 0x0, got %x", mask0)
	}
	var clean Telemetry
	DecodeThrottleFlags(mask0, &clean)
	if len(clean.HealthWarnings) != 0 || clean.UnderVoltageNow || clean.UnderVoltageOccurred {
		t.Fatalf("expected clean telemetry, got %+v", clean)
	}
}

func TestParseProcStatAndMemInfo(t *testing.T) {
	statSample := "cpu  1000 50 500 8000 200 10 40 0 0 0\ncpu0 250 10 125 2000 50 2 10 0 0 0\n"
	total, idle, ok := ParseProcStatCPU(statSample)
	if !ok || total != 9800 || idle != 8200 {
		t.Fatalf("unexpected cpu parse: total=%d idle=%d ok=%v", total, idle, ok)
	}

	memSample := "MemTotal:         524288 kB\nMemFree:          100000 kB\nMemAvailable:     393216 kB\n"
	usedMB, totalMB, pct := ParseProcMemInfoMB(memSample)
	if totalMB != 512 || usedMB != 128 || pct != 25 {
		t.Fatalf("unexpected mem parse: used=%.1f total=%.1f pct=%.1f", usedMB, totalMB, pct)
	}
}
