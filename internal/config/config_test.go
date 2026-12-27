package config

import (
	"path/filepath"
	"testing"
)

func TestStoreSaveLoadAndSecretPreservation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")

	defaults := DefaultConfig(dir)
	store, err := NewStore(cfgPath, defaults)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	cfg := store.Get()
	cfg.WiFi.HomeSSIDs = []string{"HomeWiFi"}
	cfg.Destinations = []Destination{
		{
			ID:         "nas-1",
			Name:       "Home NAS",
			Type:       DestSMB,
			Enabled:    true,
			Primary:    true,
			RemotePath: "teslacam",
			SMB: &SMBConfig{
				Host:     "192.168.1.10",
				Share:    "backups",
				Username: "tesla",
				Password: "super-secret-password",
			},
		},
	}
	cfg.Notifications = []NotificationChannel{
		{
			ID:            "tg-1",
			Name:          "Telegram Alerts",
			Type:          NotifyTelegram,
			Enabled:       true,
			OnSentryEvent: true,
			BotToken:      "12345:secret-token",
			ChatID:        "987654",
		},
	}

	if err := store.Update(cfg); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	sanitized := store.Get().Sanitized()
	if sanitized.Destinations[0].SMB.Password != RedactedSecret {
		t.Fatalf("expected SMB password redacted, got %q", sanitized.Destinations[0].SMB.Password)
	}
	if sanitized.Notifications[0].BotToken != RedactedSecret {
		t.Fatalf("expected Telegram bot token redacted, got %q", sanitized.Notifications[0].BotToken)
	}

	// Simulate UI posting sanitized config back with a name edit
	sanitized.Destinations[0].Name = "Updated Home NAS"
	if err := store.Update(sanitized); err != nil {
		t.Fatalf("Update with redacted secrets failed: %v", err)
	}

	reloaded, err := NewStore(cfgPath, defaults)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	got := reloaded.Get()
	if got.Destinations[0].Name != "Updated Home NAS" {
		t.Fatalf("expected updated name, got %q", got.Destinations[0].Name)
	}
	if got.Destinations[0].SMB.Password != "super-secret-password" {
		t.Fatalf("expected SMB password preserved, got %q", got.Destinations[0].SMB.Password)
	}
	if got.Notifications[0].BotToken != "12345:secret-token" {
		t.Fatalf("expected Telegram bot token preserved, got %q", got.Notifications[0].BotToken)
	}
}
