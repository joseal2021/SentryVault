package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sentryvault/internal/config"
)

func TestDoctorMockReportAndMBRCheck(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultConfig(dir)
	cfg.Device.MockMode = true
	cfg.Storage.MockMediaDir = filepath.Join(dir, "mock_teslacam")
	cfg.Media.MockMediaDir = filepath.Join(dir, "mock_music")
	if err := os.MkdirAll(filepath.Join(cfg.Storage.MockMediaDir, "TeslaCam"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Media.MockMediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Destinations = []config.Destination{{
		ID:      "nas-1",
		Name:    "NAS",
		Type:    config.DestSMB,
		Enabled: true,
		SMB:     &config.SMBConfig{Host: "192.168.0.10", Share: "cam"},
	}}

	rep := Run(context.Background(), cfg, "v0.4.17-test")
	if !rep.Healthy || rep.FailCount != 0 {
		t.Fatalf("expected healthy mock doctor report, got fails=%d report=%+v", rep.FailCount, rep)
	}
	if rep.PassCount < 4 {
		t.Fatalf("expected at least 4 passing checks, got %d", rep.PassCount)
	}
	cli := FormatCLI(rep)
	if !strings.Contains(cli, "SentryVault Doctor") || !strings.Contains(cli, "Result: HEALTHY") {
		t.Fatalf("unexpected FormatCLI output:\n%s", cli)
	}

	// Verify MBR signature detection
	goodImg := filepath.Join(dir, "good.img")
	badImg := filepath.Join(dir, "bad.img")
	mbr := make([]byte, 512)
	mbr[510] = 0x55
	mbr[511] = 0xAA
	_ = os.WriteFile(goodImg, mbr, 0o644)
	_ = os.WriteFile(badImg, make([]byte, 512), 0o644)

	if !hasValidMBRSignature(goodImg) {
		t.Fatalf("expected valid MBR signature detected")
	}
	if hasValidMBRSignature(badImg) {
		t.Fatalf("expected invalid MBR signature rejected")
	}
}
