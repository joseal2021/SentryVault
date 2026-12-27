package uploader

import (
	"context"
	"strings"
	"testing"

	"sentryvault/internal/config"
	"sentryvault/internal/storage"
)

func TestBuildRcloneConfigAndTargets(t *testing.T) {
	u := NewRcloneUploaderWithObscure(func(_ context.Context, plain string) (string, error) {
		return "OBS_" + plain, nil
	})
	cfg := config.DefaultConfig(t.TempDir())

	t.Run("SMB", func(t *testing.T) {
		dest := config.Destination{
			ID:         "home-nas",
			Name:       "Home NAS",
			Type:       config.DestSMB,
			RemotePath: "TeslaCam",
			SMB: &config.SMBConfig{
				Host:     "192.168.1.50",
				Share:    "media",
				Username: "sentry",
				Password: "pw",
			},
		}
		ini, err := u.BuildRcloneConfig(context.Background(), cfg, dest)
		if err != nil {
			t.Fatalf("BuildRcloneConfig SMB failed: %v", err)
		}
		if !strings.Contains(ini, "type = smb") || !strings.Contains(ini, "pass = OBS_pw") {
			t.Fatalf("unexpected SMB ini:\n%s", ini)
		}
		got := RemoteEventTarget(dest, "SentryClips/2026-12-27_10-00-00")
		want := "sv_home-nas:media/TeslaCam/SentryClips/2026-12-27_10-00-00"
		if got != want {
			t.Fatalf("target mismatch: got %q, want %q", got, want)
		}
	})

	t.Run("S3 R2", func(t *testing.T) {
		dest := config.Destination{
			ID:         "r2",
			Name:       "Cloudflare R2",
			Type:       config.DestS3,
			RemotePath: "model3",
			S3: &config.S3Config{
				Provider:        "Cloudflare",
				Endpoint:        "https://abc.r2.cloudflarestorage.com",
				Bucket:          "tesla-vault",
				AccessKeyID:     "AKIA123",
				SecretAccessKey: "SECRET",
			},
		}
		ini, err := u.BuildRcloneConfig(context.Background(), cfg, dest)
		if err != nil {
			t.Fatalf("BuildRcloneConfig S3 failed: %v", err)
		}
		if !strings.Contains(ini, "provider = Cloudflare") || !strings.Contains(ini, "endpoint = https://abc.r2.cloudflarestorage.com") {
			t.Fatalf("unexpected S3 ini:\n%s", ini)
		}
		got := RemoteEventTarget(dest, "SavedClips/2026-12-27_11-00-00")
		want := "sv_r2:tesla-vault/model3/SavedClips/2026-12-27_11-00-00"
		if got != want {
			t.Fatalf("target mismatch: got %q, want %q", got, want)
		}
	})

	t.Run("Google Drive", func(t *testing.T) {
		dest := config.Destination{
			ID:         "gdrive",
			Name:       "Google Drive",
			Type:       config.DestGDrive,
			RemotePath: "Backups/Tesla",
			GDrive: &config.GDriveConfig{
				TokenJSON: `{"access_token":"xyz"}`,
			},
		}
		ini, err := u.BuildRcloneConfig(context.Background(), cfg, dest)
		if err != nil {
			t.Fatalf("BuildRcloneConfig GDrive failed: %v", err)
		}
		if !strings.Contains(ini, "type = drive") || !strings.Contains(ini, `token = {"access_token":"xyz"}`) {
			t.Fatalf("unexpected GDrive ini:\n%s", ini)
		}
	})
}

func TestParseRcloneJSONProgress(t *testing.T) {
	line := `{"level":"info","msg":"Transferred: 50 MiB / 100 MiB","stats":{"bytes":52428800,"totalBytes":104857600,"speed":5242880}}`
	dest := config.Destination{ID: "nas", Name: "NAS"}
	ev := storage.ClipEvent{Key: "SentryClips/2026-12-27_10-00-00", TotalBytes: 104857600}

	p, ok := ParseRcloneJSONProgress(line, dest, ev)
	if !ok {
		t.Fatalf("expected progress parsed")
	}
	if p.Percent != 50 || p.BytesDone != 52428800 {
		t.Fatalf("unexpected progress: %+v", p)
	}
}
