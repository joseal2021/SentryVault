package config

import (
	"path/filepath"
	"testing"
	"time"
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

func TestRedactionAndHostSwapProtection(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig(dir)
	cfg.Destinations = []Destination{
		{
			ID:         "smb-1",
			Name:       "NAS",
			Type:       DestSMB,
			Enabled:    true,
			RemotePath: "cam",
			SMB: &SMBConfig{
				Host:     "192.168.1.50",
				Share:    "tesla",
				Username: "user",
				Password: "real-smb-password",
			},
		},
		{
			ID:         "rc-1",
			Name:       "Custom",
			Type:       DestCustomRclone,
			Enabled:    true,
			RemotePath: "cam",
			CustomRclone: &CustomRcloneConfig{
				BackendType: "webdav",
				Options: map[string]string{
					"url":  "https://dav.example.com",
					"user": "alan",
					"pass": "webdav-secret",
				},
			},
		},
	}
	cfg.Notifications = []NotificationChannel{
		{
			ID:         "disc-1",
			Name:       "Discord",
			Type:       NotifyDiscord,
			Enabled:    true,
			WebhookURL: "https://discord.com/api/webhooks/123/super-secret-hook",
			AuthToken:  "bearer-secret",
			Headers:    map[string]string{"X-Api-Key": "hdr-secret"},
		},
	}

	san := cfg.Sanitized()
	if san.Notifications[0].WebhookURL != RedactedSecret {
		t.Fatalf("expected WebhookURL redacted, got %q", san.Notifications[0].WebhookURL)
	}
	if san.Notifications[0].Headers["X-Api-Key"] != RedactedSecret {
		t.Fatalf("expected notification header redacted, got %q", san.Notifications[0].Headers["X-Api-Key"])
	}
	if san.Destinations[1].CustomRclone.Options["pass"] != RedactedSecret {
		t.Fatalf("expected custom_rclone pass redacted, got %q", san.Destinations[1].CustomRclone.Options["pass"])
	}
	if san.Destinations[1].CustomRclone.Options["user"] != "alan" {
		t.Fatalf("expected non-sensitive option preserved, got %q", san.Destinations[1].CustomRclone.Options["user"])
	}

	// Same host: redacted secrets are restored
	same := san
	PreserveRedactedSecrets(&cfg, &same)
	if same.Destinations[0].SMB.Password != "real-smb-password" {
		t.Fatalf("expected SMB password restored on same host, got %q", same.Destinations[0].SMB.Password)
	}
	if same.Destinations[1].CustomRclone.Options["pass"] != "webdav-secret" {
		t.Fatalf("expected custom_rclone pass restored on same url, got %q", same.Destinations[1].CustomRclone.Options["pass"])
	}
	if same.Notifications[0].WebhookURL != "https://discord.com/api/webhooks/123/super-secret-hook" ||
		same.Notifications[0].AuthToken != "bearer-secret" ||
		same.Notifications[0].Headers["X-Api-Key"] != "hdr-secret" {
		t.Fatalf("expected notification secrets restored on same endpoint, got %+v", same.Notifications[0])
	}

	// Host swapped: secrets MUST NOT be replayed to attacker-controlled host
	swapped := cfg.Sanitized()
	swapped.Destinations[0].SMB.Host = "evil.attacker.com"
	swapped.Destinations[1].CustomRclone.Options["url"] = "https://evil.attacker.com"
	swapped.Notifications[0].WebhookURL = "https://evil.attacker.com/collect"
	PreserveRedactedSecrets(&cfg, &swapped)
	if swapped.Destinations[0].SMB.Password != "" {
		t.Fatalf("expected SMB password cleared when host changed, got %q", swapped.Destinations[0].SMB.Password)
	}
	if swapped.Destinations[1].CustomRclone.Options["pass"] != "" {
		t.Fatalf("expected custom_rclone pass cleared when url changed, got %q", swapped.Destinations[1].CustomRclone.Options["pass"])
	}
	if swapped.Notifications[0].AuthToken != "" || swapped.Notifications[0].Headers["X-Api-Key"] != "" {
		t.Fatalf("expected notification auth/headers cleared when webhook changed, got %+v", swapped.Notifications[0])
	}
}

func TestSyncScheduleWindowAndMQTTRedaction(t *testing.T) {
	// 1. ParseClockHHMM
	if m, err := ParseClockHHMM("22:30"); err != nil || m != 22*60+30 {
		t.Fatalf("unexpected ParseClockHHMM(22:30): %d %v", m, err)
	}
	if _, err := ParseClockHHMM("25:00"); err == nil {
		t.Fatalf("expected error on invalid hour 25:00")
	}

	// 2. Overnight wrap window 22:00 -> 06:00
	sc := SyncConfig{ScheduleEnabled: true, ScheduleStart: "22:00", ScheduleEnd: "06:00"}
	at := func(h, m int) time.Time { return time.Date(2026, 12, 30, h, m, 0, 0, time.UTC) }
	if !sc.InSyncWindow(at(22, 0)) || !sc.InSyncWindow(at(23, 45)) || !sc.InSyncWindow(at(2, 15)) || !sc.InSyncWindow(at(5, 59)) {
		t.Fatalf("expected overnight times inside 22:00-06:00 window")
	}
	if sc.InSyncWindow(at(6, 0)) || sc.InSyncWindow(at(12, 30)) || sc.InSyncWindow(at(21, 59)) {
		t.Fatalf("expected daytime times outside 22:00-06:00 window")
	}

	// 3. Daytime window 09:00 -> 17:00
	day := SyncConfig{ScheduleEnabled: true, ScheduleStart: "09:00", ScheduleEnd: "17:00"}
	if !day.InSyncWindow(at(9, 0)) || !day.InSyncWindow(at(13, 30)) || day.InSyncWindow(at(17, 0)) || day.InSyncWindow(at(2, 0)) {
		t.Fatalf("unexpected daytime InSyncWindow result")
	}

	// 4. Disabled schedule always allows sync
	off := SyncConfig{ScheduleEnabled: false, ScheduleStart: "22:00", ScheduleEnd: "06:00"}
	if !off.InSyncWindow(at(12, 0)) {
		t.Fatalf("expected disabled schedule to always return true")
	}

	// 5. Validation + MQTT password redaction & host-swap protection
	cfg := DefaultConfig(t.TempDir())
	cfg.Sync.ScheduleEnabled = true
	cfg.Sync.ScheduleStart = "bad"
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected Validate error for invalid schedule_start")
	}
	cfg.Sync.ScheduleStart = "22:00"
	cfg.MQTT = MQTTConfig{
		Enabled:   true,
		BrokerURL: "tcp://192.168.0.95:1883",
		Username:  "ha",
		Password:  "mqtt-secret",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}
	san := cfg.Sanitized()
	if san.MQTT.Password != RedactedSecret {
		t.Fatalf("expected MQTT password redacted, got %q", san.MQTT.Password)
	}
	same := san
	PreserveRedactedSecrets(&cfg, &same)
	if same.MQTT.Password != "mqtt-secret" {
		t.Fatalf("expected MQTT password restored for same broker, got %q", same.MQTT.Password)
	}
	swapped := cfg.Sanitized()
	swapped.MQTT.BrokerURL = "tcp://evil.example.com:1883"
	PreserveRedactedSecrets(&cfg, &swapped)
	if swapped.MQTT.Password != "" {
		t.Fatalf("expected MQTT password cleared when broker_url changed, got %q", swapped.MQTT.Password)
	}
}
