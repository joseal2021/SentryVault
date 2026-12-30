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
