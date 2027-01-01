package uploader

import (
	"context"
	"os"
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

func TestRcloneSecurityHardening(t *testing.T) {
	u := NewRcloneUploaderWithObscure(func(_ context.Context, plain string) (string, error) {
		return "OBS_" + plain, nil
	})
	cfg := config.DefaultConfig(t.TempDir())

	// 1. Reject INI newline injection
	badSMB := config.Destination{
		ID:   "nas",
		Name: "NAS",
		Type: config.DestSMB,
		SMB: &config.SMBConfig{
			Host:  "192.168.1.50\n[evil]\ntype = local",
			Share: "media",
		},
	}
	if _, err := u.BuildRcloneConfig(context.Background(), cfg, badSMB); err == nil {
		t.Fatal("expected newline injection in SMB host to be rejected")
	}

	// 2. Reject dangerous custom rclone backend types & options
	for _, bt := range []string{"local", "alias", "combine", "webdav\n[evil]"} {
		d := config.Destination{
			ID:           "c1",
			Name:         "Custom",
			Type:         config.DestCustomRclone,
			CustomRclone: &config.CustomRcloneConfig{BackendType: bt},
		}
		if _, err := u.BuildRcloneConfig(context.Background(), cfg, d); err == nil {
			t.Fatalf("expected custom_rclone backend_type %q to be rejected", bt)
		}
	}
	for _, opt := range []string{"ssh", "server_command", "key_file", "bad key"} {
		d := config.Destination{
			ID:   "c2",
			Name: "Custom",
			Type: config.DestCustomRclone,
			CustomRclone: &config.CustomRcloneConfig{
				BackendType: "webdav",
				Options:     map[string]string{opt: "value"},
			},
		}
		if _, err := u.BuildRcloneConfig(context.Background(), cfg, d); err == nil {
			t.Fatalf("expected custom_rclone option %q to be rejected", opt)
		}
	}

	// 3. Per-invocation ephemeral config + SFTP key cleaned up properly (even when RcloneConfigPath is empty)
	cfgNoPath := cfg
	cfgNoPath.Sync.RcloneConfigPath = ""
	sftpDest := config.Destination{
		ID:   "sftp1",
		Name: "SFTP",
		Type: config.DestSFTP,
		SFTP: &config.SFTPConfig{
			Host:     "192.168.1.99",
			Username: "tesla",
			KeyPEM:   "-----BEGIN OPENSSH PRIVATE KEY-----\nfake\n-----END OPENSSH PRIVATE KEY-----\n",
		},
	}
	confPath, cleanup, err := u.WriteTempRcloneConfig(context.Background(), cfgNoPath, sftpDest)
	if err != nil {
		t.Fatalf("WriteTempRcloneConfig failed: %v", err)
	}
	raw, err := os.ReadFile(confPath)
	if err != nil {
		t.Fatalf("expected temp rclone config at %s: %v", confPath, err)
	}
	var keyFilePath string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "key_file = ") {
			keyFilePath = strings.TrimSpace(strings.TrimPrefix(line, "key_file = "))
		}
	}
	if keyFilePath == "" {
		t.Fatalf("expected key_file in generated rclone.conf:\n%s", string(raw))
	}
	if _, err := os.Stat(keyFilePath); err != nil {
		t.Fatalf("expected temp SFTP key file at %s: %v", keyFilePath, err)
	}
	cleanup()
	if _, err := os.Stat(confPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp rclone config removed on cleanup")
	}
	if _, err := os.Stat(keyFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected temp SFTP key file removed on cleanup")
	}
}
