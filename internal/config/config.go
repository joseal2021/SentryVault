package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const RedactedSecret = "********"

type Config struct {
	Device        DeviceConfig          `json:"device"`
	Storage       StorageConfig         `json:"storage"`
	Media         MediaConfig           `json:"media"`
	WiFi          WiFiConfig            `json:"wifi"`
	Sync          SyncConfig            `json:"sync"`
	Retention     RetentionConfig       `json:"retention"`
	Update        UpdateConfig          `json:"update"`
	Auth          AuthConfig            `json:"auth"`
	MQTT          MQTTConfig            `json:"mqtt"`
	Destinations  []Destination         `json:"destinations"`
	Notifications []NotificationChannel `json:"notifications"`
}

type MQTTConfig struct {
	Enabled         bool   `json:"enabled"`
	BrokerURL       string `json:"broker_url"`                  // e.g. "tcp://192.168.0.95:1883" or "tls://broker:8883"
	Username        string `json:"username,omitempty"`
	Password        string `json:"password,omitempty"`
	TopicPrefix     string `json:"topic_prefix,omitempty"`      // default "sentryvault"
	DiscoveryPrefix string `json:"discovery_prefix,omitempty"`  // default "homeassistant"
	PublishSec      int    `json:"publish_interval_sec"`        // default 30
}

type AuthConfig struct {
	Enabled      bool   `json:"enabled"`
	PasswordHash string `json:"password_hash,omitempty"` // PBKDF2-HMAC-SHA256 salted hash
}

type UpdateConfig struct {
	Repo        string `json:"repo"`                   // e.g. "joseal2021/SentryVault"
	GitHubToken string `json:"github_token,omitempty"` // optional fine-grained read-only PAT for private repos
}

type MediaConfig struct {
	Enabled      bool          `json:"enabled"`
	ImagePath    string        `json:"image_path"`
	MountPoint   string        `json:"mount_point"`
	StagingDir   string        `json:"staging_dir"`
	Filesystem   string        `json:"filesystem"` // "exfat" or "vfat"
	MockMediaDir string        `json:"mock_media_dir,omitempty"`
	YtDlpBinary  string        `json:"ytdlp_binary"`
	FFmpegBinary string        `json:"ffmpeg_binary"`
	Sources      []MediaSource `json:"sources"`
}

type MediaSourceType string

const (
	MediaRcloneMirror   MediaSourceType = "rclone_mirror"
	MediaAudiobookshelf MediaSourceType = "audiobookshelf"
	MediaSubsonic       MediaSourceType = "subsonic"
	MediaPodcastRSS     MediaSourceType = "podcast_rss"
	MediaYtDlp          MediaSourceType = "ytdlp"
)

type MediaSource struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Type         MediaSourceType `json:"type"`
	Enabled      bool            `json:"enabled"`
	TargetFolder string          `json:"target_folder"` // e.g. "Music", "Audiobooks", "Playlists/RoadTrip", "Podcasts"

	RcloneMirror   *RcloneMirrorSource   `json:"rclone_mirror,omitempty"`
	Audiobookshelf *AudiobookshelfSource `json:"audiobookshelf,omitempty"`
	Subsonic       *SubsonicSource       `json:"subsonic,omitempty"`
	PodcastRSS     *PodcastRSSSource     `json:"podcast_rss,omitempty"`
	YtDlp          *YtDlpSource          `json:"ytdlp,omitempty"`
}

type RcloneMirrorSource struct {
	DestinationID    string `json:"destination_id"` // references a configured Destination ID
	RemoteSubpath    string `json:"remote_subpath"` // folder inside that destination
	DeleteExtraneous bool   `json:"delete_extraneous"`
}

type AudiobookshelfSource struct {
	ServerURL      string `json:"server_url"`
	APIKey         string `json:"api_key"`
	LibraryID      string `json:"library_id"`
	CollectionID   string `json:"collection_id,omitempty"`
	OnlyInProgress bool   `json:"only_in_progress"`
}

type SubsonicSource struct {
	ServerURL     string   `json:"server_url"`
	Username      string   `json:"username"`
	Password      string   `json:"password"`
	PlaylistNames []string `json:"playlist_names"` // empty = sync all playlists
	TranscodeMP3  bool     `json:"transcode_mp3"`
}

type PodcastRSSSource struct {
	FeedURL     string `json:"feed_url"`
	MaxEpisodes int    `json:"max_episodes"` // keep latest N episodes (default 5)
}

type YtDlpSource struct {
	URL          string `json:"url"`
	AudioFormat  string `json:"audio_format"`  // "mp3", "m4a", "opus" (default "mp3")
	AudioQuality string `json:"audio_quality"` // e.g. "192K" or "0"
	MaxItems     int    `json:"max_items"`     // max tracks per sync (default 50)
}

type DeviceConfig struct {
	Name         string `json:"name"`
	ListenAddr   string `json:"listen_addr"`
	DataDir      string `json:"data_dir"`
	MockMode     bool   `json:"mock_mode"`
	DashboardURL string `json:"dashboard_url,omitempty"` // e.g. "http://sentryvault.local" for deep-linked push alerts
}

func (d DeviceConfig) EffectiveDashboardURL() string {
	u := strings.TrimRight(strings.TrimSpace(d.DashboardURL), "/")
	if u != "" && (strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://")) {
		return u
	}
	return "http://sentryvault.local"
}

type StorageConfig struct {
	ImagePath    string `json:"image_path"`
	MountPoint   string `json:"mount_point"`
	Filesystem   string `json:"filesystem"` // "exfat" or "vfat"
	GadgetName   string `json:"gadget_name"`
	MockMediaDir string `json:"mock_media_dir,omitempty"`
}

type WiFiConfig struct {
	HomeSSIDs        []string `json:"home_ssids"`
	CheckIntervalSec int      `json:"check_interval_sec"`
	SettleDelaySec   int      `json:"settle_delay_sec"`
	SyncCooldownSec  int      `json:"sync_cooldown_sec"`
	Interface        string   `json:"interface"`
	Provisioned      bool     `json:"provisioned"`
	HotspotSSID      string   `json:"hotspot_ssid"`
	HotspotPassword  string   `json:"hotspot_password,omitempty"`
	HotspotIP        string   `json:"hotspot_ip"`
	BootWaitSec      int      `json:"boot_wait_sec"`
}

type SyncConfig struct {
	Enabled            bool     `json:"enabled"`
	DefaultFolders     []string `json:"default_folders"` // e.g. SentryClips, SavedClips, RecentClips
	BandwidthLimit     string   `json:"bandwidth_limit"` // rclone format e.g. "5M", "" for unlimited
	RcloneBinary       string   `json:"rclone_binary"`
	RcloneConfigPath   string   `json:"rclone_config_path"`
	RcloneTransfers    int      `json:"rclone_transfers"`
	ScheduleEnabled    bool     `json:"schedule_enabled"`             // when true, auto-sync only runs inside ScheduleStart..ScheduleEnd
	ScheduleStart      string   `json:"schedule_start,omitempty"`     // "HH:MM" 24h local time (e.g. "22:00")
	ScheduleEnd        string   `json:"schedule_end,omitempty"`       // "HH:MM" 24h local time (e.g. "06:00")
	ScheduleApplyMedia bool     `json:"schedule_apply_media"`         // also pause YT/ABS background downloads outside window
}

// ParseClockHHMM parses a 24-hour "HH:MM" string into minutes since midnight [0..1439].
func ParseClockHHMM(s string) (int, error) {
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ":")
	if len(parts) != 2 || len(parts[0]) != 2 || len(parts[1]) != 2 {
		return 0, fmt.Errorf("invalid time %q (expected HH:MM)", s)
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("invalid time %q (expected 00:00..23:59)", s)
	}
	return h*60 + m, nil
}

// InSyncWindow reports whether now falls inside the configured sync schedule window.
// Supports overnight wrap-around windows (e.g., 22:00 -> 06:00). Always returns true if schedule is disabled.
func (s SyncConfig) InSyncWindow(now time.Time) bool {
	if !s.ScheduleEnabled {
		return true
	}
	startMin, err1 := ParseClockHHMM(s.ScheduleStart)
	endMin, err2 := ParseClockHHMM(s.ScheduleEnd)
	if err1 != nil || err2 != nil || startMin == endMin {
		return true
	}
	curMin := now.Hour()*60 + now.Minute()
	if startMin < endMin {
		return curMin >= startMin && curMin < endMin
	}
	// Overnight wrap: e.g. 22:00 -> 06:00 means [22:00..23:59] OR [00:00..05:59]
	return curMin >= startMin || curMin < endMin
}

func (s SyncConfig) WindowLabel() string {
	if !s.ScheduleEnabled || strings.TrimSpace(s.ScheduleStart) == "" || strings.TrimSpace(s.ScheduleEnd) == "" {
		return ""
	}
	return strings.TrimSpace(s.ScheduleStart) + "–" + strings.TrimSpace(s.ScheduleEnd)
}

type RetentionConfig struct {
	Enabled            bool `json:"enabled"`
	MaxAgeDays         int  `json:"max_age_days"`
	MaxUsagePercent    int  `json:"max_usage_percent"`
	DeleteOnlyUploaded bool `json:"delete_only_uploaded"`
	PruneRecentClips   bool `json:"prune_recent_clips"`
}

type DestinationType string

const (
	DestSMB          DestinationType = "smb"
	DestSFTP         DestinationType = "sftp"
	DestGDrive       DestinationType = "gdrive"
	DestS3           DestinationType = "s3"
	DestCustomRclone DestinationType = "rclone"
)

type Destination struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Type       DestinationType `json:"type"`
	Enabled    bool            `json:"enabled"`
	Primary    bool            `json:"primary"`
	Folders    []string        `json:"folders,omitempty"` // empty = inherit Sync.DefaultFolders
	RemotePath string          `json:"remote_path"`

	SMB          *SMBConfig          `json:"smb,omitempty"`
	SFTP         *SFTPConfig         `json:"sftp,omitempty"`
	GDrive       *GDriveConfig       `json:"gdrive,omitempty"`
	S3           *S3Config           `json:"s3,omitempty"`
	CustomRclone *CustomRcloneConfig `json:"custom_rclone,omitempty"`
}

type SMBConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port,omitempty"`
	Share    string `json:"share"`
	Username string `json:"username"`
	Password string `json:"password"`
	Domain   string `json:"domain,omitempty"`
}

type SFTPConfig struct {
	Host       string `json:"host"`
	Port       int    `json:"port,omitempty"`
	Username   string `json:"username"`
	Password   string `json:"password,omitempty"`
	KeyFile    string `json:"key_file,omitempty"`
	KeyPEM     string `json:"key_pem,omitempty"`
	Passphrase string `json:"passphrase,omitempty"`
}

type GDriveConfig struct {
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	TokenJSON    string `json:"token_json"` // Output of `rclone authorize "drive"`
	RootFolderID string `json:"root_folder_id,omitempty"`
	TeamDriveID  string `json:"team_drive_id,omitempty"`
}

type S3Config struct {
	Provider        string `json:"provider"` // AWS, Cloudflare, Backblaze, Minio, Other
	Endpoint        string `json:"endpoint,omitempty"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	ACL             string `json:"acl,omitempty"`
}

type CustomRcloneConfig struct {
	BackendType string            `json:"backend_type"`
	Options     map[string]string `json:"options"`
}

type NotificationType string

const (
	NotifyDiscord  NotificationType = "discord"
	NotifyTelegram NotificationType = "telegram"
	NotifyNtfy     NotificationType = "ntfy"
	NotifyWebhook  NotificationType = "webhook"
)

type NotificationChannel struct {
	ID      string           `json:"id"`
	Name    string           `json:"name"`
	Type    NotificationType `json:"type"`
	Enabled bool             `json:"enabled"`

	OnSentryEvent bool `json:"on_sentry_event"`
	OnSavedEvent  bool `json:"on_saved_event"`
	OnSyncSummary bool `json:"on_sync_summary"`
	OnError       bool `json:"on_error"`
	OnLowStorage  bool `json:"on_low_storage"`

	// Channel-specific fields
	WebhookURL string            `json:"webhook_url,omitempty"` // Discord or generic webhook
	BotToken   string            `json:"bot_token,omitempty"`   // Telegram
	ChatID     string            `json:"chat_id,omitempty"`     // Telegram
	TopicURL   string            `json:"topic_url,omitempty"`   // ntfy e.g. https://ntfy.sh/my-tesla
	AuthToken  string            `json:"auth_token,omitempty"`  // ntfy bearer token or webhook bearer
	Headers    map[string]string `json:"headers,omitempty"`     // generic webhook custom headers
}

// DefaultConfig returns production defaults tuned for a Raspberry Pi Zero 2 W.
func DefaultConfig(dataDir string) Config {
	if dataDir == "" {
		dataDir = "/data"
	}
	return Config{
		Device: DeviceConfig{
			Name:       "SentryVault",
			ListenAddr: ":8080",
			DataDir:    dataDir,
			MockMode:   false,
		},
		Storage: StorageConfig{
			ImagePath:  filepath.Join(dataDir, "backing", "teslacam.img"),
			MountPoint: "/mnt/teslacam",
			Filesystem: "vfat", // FAT32 supports Tesla, fsck -p, AND Linux fstrim for XFS reflink reclamation
			GadgetName: "sentryvault",
		},
		Media: MediaConfig{
			Enabled:      true,
			ImagePath:    filepath.Join(dataDir, "backing", "music.img"),
			MountPoint:   "/mnt/teslamedia",
			StagingDir:   filepath.Join(dataDir, "media_staging"),
			Filesystem:   "vfat",
			YtDlpBinary:  "yt-dlp",
			FFmpegBinary: "ffmpeg",
			Sources:      []MediaSource{},
		},
		WiFi: WiFiConfig{
			HomeSSIDs:        []string{},
			CheckIntervalSec: 30,
			SettleDelaySec:   60,
			SyncCooldownSec:  900,
			Interface:        "wlan0",
			Provisioned:      false,
			HotspotSSID:      "SentryVault-Setup",
			HotspotPassword:  "",
			HotspotIP:        "192.168.4.1",
			BootWaitSec:      25,
		},
		Sync: SyncConfig{
			Enabled:            true,
			DefaultFolders:     []string{"SentryClips", "SavedClips", "TeslaTrackMode"},
			BandwidthLimit:     "",
			RcloneBinary:       "rclone",
			RcloneConfigPath:   filepath.Join(dataDir, "config", "rclone.conf"),
			RcloneTransfers:    1, // Serialized transfer avoids RAM/I/O thrashing on 512MB Pi Zero 2 W
			ScheduleEnabled:    false,
			ScheduleStart:      "22:00",
			ScheduleEnd:        "06:00",
			ScheduleApplyMedia: false,
		},
		Retention: RetentionConfig{
			Enabled:            true,
			MaxAgeDays:         30,
			MaxUsagePercent:    80,
			DeleteOnlyUploaded: true,
			PruneRecentClips:   false,
		},
		Update: UpdateConfig{
			Repo: "joseal2021/SentryVault",
		},
		MQTT: MQTTConfig{
			Enabled:         false,
			TopicPrefix:     "sentryvault",
			DiscoveryPrefix: "homeassistant",
			PublishSec:      30,
		},
		Destinations:  []Destination{},
		Notifications: []NotificationChannel{},
	}
}

func (c *Config) Validate() error {
	if c.Device.ListenAddr == "" {
		return errors.New("device.listen_addr is required")
	}
	if c.Storage.Filesystem != "exfat" && c.Storage.Filesystem != "vfat" {
		return fmt.Errorf("storage.filesystem must be 'exfat' or 'vfat', got %q", c.Storage.Filesystem)
	}
	if c.WiFi.CheckIntervalSec < 5 {
		return errors.New("wifi.check_interval_sec must be >= 5")
	}
	if c.WiFi.SettleDelaySec < 0 {
		return errors.New("wifi.settle_delay_sec must be >= 0")
	}
	if c.WiFi.SyncCooldownSec < 10 {
		return errors.New("wifi.sync_cooldown_sec must be >= 10")
	}
	if c.WiFi.HotspotPassword != "" && len(c.WiFi.HotspotPassword) < 8 {
		return errors.New("wifi.hotspot_password must be empty (open) or at least 8 characters")
	}
	if c.Retention.MaxUsagePercent < 10 || c.Retention.MaxUsagePercent > 98 {
		return errors.New("retention.max_usage_percent must be between 10 and 98")
	}
	if c.Retention.MaxAgeDays < 0 {
		return errors.New("retention.max_age_days must be >= 0")
	}
	if c.Sync.RcloneTransfers < 1 || c.Sync.RcloneTransfers > 16 {
		return errors.New("sync.rclone_transfers must be between 1 and 16")
	}
	if c.Sync.ScheduleEnabled {
		if _, err := ParseClockHHMM(c.Sync.ScheduleStart); err != nil {
			return fmt.Errorf("sync.schedule_start: %w", err)
		}
		if _, err := ParseClockHHMM(c.Sync.ScheduleEnd); err != nil {
			return fmt.Errorf("sync.schedule_end: %w", err)
		}
	}
	if c.MQTT.Enabled {
		if strings.TrimSpace(c.MQTT.BrokerURL) == "" {
			return errors.New("mqtt.broker_url is required when MQTT is enabled")
		}
		if c.MQTT.PublishSec != 0 && (c.MQTT.PublishSec < 5 || c.MQTT.PublishSec > 3600) {
			return errors.New("mqtt.publish_interval_sec must be between 5 and 3600")
		}
	}

	destIDs := make(map[string]struct{}, len(c.Destinations))
	for _, d := range c.Destinations {
		if strings.TrimSpace(d.ID) == "" {
			return errors.New("destination id is required")
		}
		if _, dup := destIDs[d.ID]; dup {
			return fmt.Errorf("duplicate destination id %q", d.ID)
		}
		destIDs[d.ID] = struct{}{}
		if err := d.Validate(); err != nil {
			return fmt.Errorf("destination %q: %w", d.ID, err)
		}
	}

	notifIDs := make(map[string]struct{}, len(c.Notifications))
	for _, n := range c.Notifications {
		if strings.TrimSpace(n.ID) == "" {
			return errors.New("notification id is required")
		}
		if _, dup := notifIDs[n.ID]; dup {
			return fmt.Errorf("duplicate notification id %q", n.ID)
		}
		notifIDs[n.ID] = struct{}{}
		if err := n.Validate(); err != nil {
			return fmt.Errorf("notification %q: %w", n.ID, err)
		}
	}

	if c.Media.Filesystem != "" && c.Media.Filesystem != "exfat" && c.Media.Filesystem != "vfat" {
		return fmt.Errorf("media.filesystem must be 'exfat' or 'vfat', got %q", c.Media.Filesystem)
	}
	mediaIDs := make(map[string]struct{}, len(c.Media.Sources))
	for _, ms := range c.Media.Sources {
		if strings.TrimSpace(ms.ID) == "" {
			return errors.New("media source id is required")
		}
		if _, dup := mediaIDs[ms.ID]; dup {
			return fmt.Errorf("duplicate media source id %q", ms.ID)
		}
		mediaIDs[ms.ID] = struct{}{}
		if err := ms.Validate(); err != nil {
			return fmt.Errorf("media source %q: %w", ms.ID, err)
		}
	}

	return nil
}

func (m MediaSource) Validate() error {
	if strings.TrimSpace(m.Name) == "" {
		return errors.New("name is required")
	}
	switch m.Type {
	case MediaRcloneMirror:
		if m.RcloneMirror == nil || strings.TrimSpace(m.RcloneMirror.DestinationID) == "" {
			return errors.New("rclone_mirror destination_id is required")
		}
	case MediaAudiobookshelf:
		if m.Audiobookshelf == nil || strings.TrimSpace(m.Audiobookshelf.ServerURL) == "" {
			return errors.New("audiobookshelf server_url is required")
		}
		if m.Enabled && strings.TrimSpace(m.Audiobookshelf.APIKey) == "" {
			return errors.New("audiobookshelf api_key is required when enabled")
		}
	case MediaSubsonic:
		if m.Subsonic == nil || strings.TrimSpace(m.Subsonic.ServerURL) == "" || strings.TrimSpace(m.Subsonic.Username) == "" {
			return errors.New("subsonic server_url and username are required")
		}
	case MediaPodcastRSS:
		if m.PodcastRSS == nil || strings.TrimSpace(m.PodcastRSS.FeedURL) == "" {
			return errors.New("podcast_rss feed_url is required")
		}
	case MediaYtDlp:
		if m.YtDlp == nil || strings.TrimSpace(m.YtDlp.URL) == "" {
			return errors.New("ytdlp url is required")
		}
	default:
		return fmt.Errorf("unsupported media source type %q", m.Type)
	}
	return nil
}

func (d Destination) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return errors.New("name is required")
	}
	switch d.Type {
	case DestSMB:
		if d.SMB == nil || d.SMB.Host == "" || d.SMB.Share == "" {
			return errors.New("smb host and share are required")
		}
	case DestSFTP:
		if d.SFTP == nil || d.SFTP.Host == "" || d.SFTP.Username == "" {
			return errors.New("sftp host and username are required")
		}
	case DestGDrive:
		if d.GDrive == nil {
			return errors.New("gdrive configuration is required")
		}
		if d.Enabled && strings.TrimSpace(d.GDrive.TokenJSON) == "" {
			return errors.New("gdrive token_json is required when enabled")
		}
	case DestS3:
		if d.S3 == nil || d.S3.Bucket == "" || d.S3.AccessKeyID == "" {
			return errors.New("s3 bucket and access_key_id are required")
		}
	case DestCustomRclone:
		if d.CustomRclone == nil || strings.TrimSpace(d.CustomRclone.BackendType) == "" {
			return errors.New("custom_rclone backend_type is required")
		}
	default:
		return fmt.Errorf("unsupported destination type %q", d.Type)
	}
	return nil
}

func (n NotificationChannel) Validate() error {
	if strings.TrimSpace(n.Name) == "" {
		return errors.New("name is required")
	}
	switch n.Type {
	case NotifyDiscord, NotifyWebhook:
		if n.Enabled && strings.TrimSpace(n.WebhookURL) == "" {
			return errors.New("webhook_url is required when enabled")
		}
	case NotifyTelegram:
		if n.Enabled && (strings.TrimSpace(n.BotToken) == "" || strings.TrimSpace(n.ChatID) == "") {
			return errors.New("bot_token and chat_id are required when enabled")
		}
	case NotifyNtfy:
		if n.Enabled && strings.TrimSpace(n.TopicURL) == "" {
			return errors.New("topic_url is required when enabled")
		}
	default:
		return fmt.Errorf("unsupported notification type %q", n.Type)
	}
	return nil
}

// EffectiveFolders returns destination-specific folders or falls back to Sync.DefaultFolders.
func (d Destination) EffectiveFolders(defaults []string) []string {
	if len(d.Folders) > 0 {
		return d.Folders
	}
	if len(defaults) > 0 {
		return defaults
	}
	return []string{"SentryClips", "SavedClips"}
}

func isSensitiveOptionKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	for _, needle := range []string{"pass", "secret", "token", "key", "auth", "cred", "pwd"} {
		if strings.Contains(k, needle) {
			return true
		}
	}
	return false
}

func sameTarget(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(strings.TrimSpace(a), "/"), strings.TrimRight(strings.TrimSpace(b), "/"))
}

func sameCustomRcloneEndpoint(nextOpts, prevOpts map[string]string) bool {
	endpointKeys := []string{"host", "endpoint", "url", "server", "remote", "bucket", "share"}
	for _, k := range endpointKeys {
		var nv, pv string
		for nk, v := range nextOpts {
			if strings.EqualFold(strings.TrimSpace(nk), k) {
				nv = v
				break
			}
		}
		for pk, v := range prevOpts {
			if strings.EqualFold(strings.TrimSpace(pk), k) {
				pv = v
				break
			}
		}
		if !sameTarget(nv, pv) {
			return false
		}
	}
	return true
}

// Sanitized returns a deep copy of Config with credentials masked for UI responses.
func (c Config) Sanitized() Config {
	raw, _ := json.Marshal(c)
	var cp Config
	_ = json.Unmarshal(raw, &cp)

	for i := range cp.Destinations {
		d := &cp.Destinations[i]
		if d.SMB != nil && d.SMB.Password != "" {
			d.SMB.Password = RedactedSecret
		}
		if d.SFTP != nil {
			if d.SFTP.Password != "" {
				d.SFTP.Password = RedactedSecret
			}
			if d.SFTP.KeyPEM != "" {
				d.SFTP.KeyPEM = RedactedSecret
			}
			if d.SFTP.Passphrase != "" {
				d.SFTP.Passphrase = RedactedSecret
			}
		}
		if d.GDrive != nil {
			if d.GDrive.ClientSecret != "" {
				d.GDrive.ClientSecret = RedactedSecret
			}
			if d.GDrive.TokenJSON != "" {
				d.GDrive.TokenJSON = RedactedSecret
			}
		}
		if d.S3 != nil && d.S3.SecretAccessKey != "" {
			d.S3.SecretAccessKey = RedactedSecret
		}
		if d.CustomRclone != nil && len(d.CustomRclone.Options) > 0 {
			for k, v := range d.CustomRclone.Options {
				if v != "" && isSensitiveOptionKey(k) {
					d.CustomRclone.Options[k] = RedactedSecret
				}
			}
		}
	}

	for i := range cp.Notifications {
		n := &cp.Notifications[i]
		if n.WebhookURL != "" {
			n.WebhookURL = RedactedSecret
		}
		if n.BotToken != "" {
			n.BotToken = RedactedSecret
		}
		if n.AuthToken != "" {
			n.AuthToken = RedactedSecret
		}
		for k, v := range n.Headers {
			if v != "" {
				n.Headers[k] = RedactedSecret
			}
		}
	}

	for i := range cp.Media.Sources {
		ms := &cp.Media.Sources[i]
		if ms.Audiobookshelf != nil && ms.Audiobookshelf.APIKey != "" {
			ms.Audiobookshelf.APIKey = RedactedSecret
		}
		if ms.Subsonic != nil && ms.Subsonic.Password != "" {
			ms.Subsonic.Password = RedactedSecret
		}
	}
	if cp.WiFi.HotspotPassword != "" {
		cp.WiFi.HotspotPassword = RedactedSecret
	}
	if cp.Update.GitHubToken != "" {
		cp.Update.GitHubToken = RedactedSecret
	}
	if cp.Auth.PasswordHash != "" {
		cp.Auth.PasswordHash = RedactedSecret
	}
	if cp.MQTT.Password != "" {
		cp.MQTT.Password = RedactedSecret
	}

	return cp
}

// PreserveRedactedSecrets copies existing secrets into incoming config wherever
// the caller sent RedactedSecret back unchanged AND the target host/endpoint
// has not been swapped (preventing credential exfiltration to an attacker host).
func PreserveRedactedSecrets(existing, incoming *Config) {
	destByID := make(map[string]Destination, len(existing.Destinations))
	for _, d := range existing.Destinations {
		destByID[d.ID] = d
	}

	for i := range incoming.Destinations {
		d := &incoming.Destinations[i]
		prev, ok := destByID[d.ID]
		if !ok {
			continue
		}
		if d.SMB != nil && prev.SMB != nil && d.SMB.Password == RedactedSecret {
			if sameTarget(d.SMB.Host, prev.SMB.Host) && d.SMB.Port == prev.SMB.Port && sameTarget(d.SMB.Share, prev.SMB.Share) {
				d.SMB.Password = prev.SMB.Password
			} else {
				d.SMB.Password = ""
			}
		}
		if d.SFTP != nil && prev.SFTP != nil {
			prevPort := prev.SFTP.Port
			if prevPort <= 0 {
				prevPort = 22
			}
			curPort := d.SFTP.Port
			if curPort <= 0 {
				curPort = 22
			}
			sameHost := sameTarget(d.SFTP.Host, prev.SFTP.Host) && curPort == prevPort
			if d.SFTP.Password == RedactedSecret {
				if sameHost {
					d.SFTP.Password = prev.SFTP.Password
				} else {
					d.SFTP.Password = ""
				}
			}
			if d.SFTP.KeyPEM == RedactedSecret {
				if sameHost {
					d.SFTP.KeyPEM = prev.SFTP.KeyPEM
				} else {
					d.SFTP.KeyPEM = ""
				}
			}
			if d.SFTP.Passphrase == RedactedSecret {
				if sameHost {
					d.SFTP.Passphrase = prev.SFTP.Passphrase
				} else {
					d.SFTP.Passphrase = ""
				}
			}
		}
		if d.GDrive != nil && prev.GDrive != nil {
			if d.GDrive.ClientSecret == RedactedSecret {
				d.GDrive.ClientSecret = prev.GDrive.ClientSecret
			}
			if d.GDrive.TokenJSON == RedactedSecret {
				d.GDrive.TokenJSON = prev.GDrive.TokenJSON
			}
		}
		if d.S3 != nil && prev.S3 != nil && d.S3.SecretAccessKey == RedactedSecret {
			if sameTarget(d.S3.Endpoint, prev.S3.Endpoint) &&
				sameTarget(d.S3.Provider, prev.S3.Provider) &&
				sameTarget(d.S3.Region, prev.S3.Region) &&
				sameTarget(d.S3.Bucket, prev.S3.Bucket) {
				d.S3.SecretAccessKey = prev.S3.SecretAccessKey
			} else {
				d.S3.SecretAccessKey = ""
			}
		}
		if d.CustomRclone != nil && prev.CustomRclone != nil && len(d.CustomRclone.Options) > 0 {
			sameBackend := sameTarget(d.CustomRclone.BackendType, prev.CustomRclone.BackendType) &&
				sameCustomRcloneEndpoint(d.CustomRclone.Options, prev.CustomRclone.Options)
			for k, v := range d.CustomRclone.Options {
				if v == RedactedSecret {
					if sameBackend {
						d.CustomRclone.Options[k] = prev.CustomRclone.Options[k]
					} else {
						d.CustomRclone.Options[k] = ""
					}
				}
			}
		}
	}

	notifByID := make(map[string]NotificationChannel, len(existing.Notifications))
	for _, n := range existing.Notifications {
		notifByID[n.ID] = n
	}

	for i := range incoming.Notifications {
		n := &incoming.Notifications[i]
		prev, ok := notifByID[n.ID]
		if !ok {
			continue
		}
		if n.WebhookURL == RedactedSecret {
			if n.Type == prev.Type {
				n.WebhookURL = prev.WebhookURL
			} else {
				n.WebhookURL = ""
			}
		}
		sameEndpoint := n.Type == prev.Type && sameTarget(n.WebhookURL, prev.WebhookURL) && sameTarget(n.TopicURL, prev.TopicURL)
		if n.BotToken == RedactedSecret {
			if n.Type == prev.Type {
				n.BotToken = prev.BotToken
			} else {
				n.BotToken = ""
			}
		}
		if n.AuthToken == RedactedSecret {
			if sameEndpoint {
				n.AuthToken = prev.AuthToken
			} else {
				n.AuthToken = ""
			}
		}
		for k, v := range n.Headers {
			if v == RedactedSecret {
				if sameEndpoint && prev.Headers != nil {
					n.Headers[k] = prev.Headers[k]
				} else {
					n.Headers[k] = ""
				}
			}
		}
	}

	mediaByID := make(map[string]MediaSource, len(existing.Media.Sources))
	for _, ms := range existing.Media.Sources {
		mediaByID[ms.ID] = ms
	}
	for i := range incoming.Media.Sources {
		ms := &incoming.Media.Sources[i]
		prev, ok := mediaByID[ms.ID]
		if !ok {
			continue
		}
		if ms.Audiobookshelf != nil && prev.Audiobookshelf != nil && ms.Audiobookshelf.APIKey == RedactedSecret {
			if sameTarget(ms.Audiobookshelf.ServerURL, prev.Audiobookshelf.ServerURL) {
				ms.Audiobookshelf.APIKey = prev.Audiobookshelf.APIKey
			} else {
				ms.Audiobookshelf.APIKey = ""
			}
		}
		if ms.Subsonic != nil && prev.Subsonic != nil && ms.Subsonic.Password == RedactedSecret {
			if sameTarget(ms.Subsonic.ServerURL, prev.Subsonic.ServerURL) {
				ms.Subsonic.Password = prev.Subsonic.Password
			} else {
				ms.Subsonic.Password = ""
			}
		}
	}
	if incoming.WiFi.HotspotPassword == RedactedSecret {
		incoming.WiFi.HotspotPassword = existing.WiFi.HotspotPassword
	}
	if incoming.Update.GitHubToken == RedactedSecret {
		incoming.Update.GitHubToken = existing.Update.GitHubToken
	}
	if incoming.Auth.PasswordHash == RedactedSecret || (incoming.Auth.Enabled && incoming.Auth.PasswordHash == "") {
		incoming.Auth.PasswordHash = existing.Auth.PasswordHash
	}
	if incoming.MQTT.Password == RedactedSecret {
		if sameTarget(incoming.MQTT.BrokerURL, existing.MQTT.BrokerURL) {
			incoming.MQTT.Password = existing.MQTT.Password
		} else {
			incoming.MQTT.Password = ""
		}
	}
}

// Store manages thread-safe reading and atomic disk persistence of Config.
type Store struct {
	mu   sync.RWMutex
	path string
	cfg  Config
}

func NewStore(path string, defaults Config) (*Store, error) {
	s := &Store{
		path: path,
		cfg:  defaults,
	}
	if _, err := os.Stat(path); err == nil {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		loaded := defaults
		if err := json.Unmarshal(data, &loaded); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
		if err := loaded.Validate(); err != nil {
			return nil, fmt.Errorf("invalid config %s: %w", path, err)
		}
		s.cfg = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat config %s: %w", path, err)
	} else {
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) Path() string {
	return s.path
}

func (s *Store) Get() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	raw, _ := json.Marshal(s.cfg)
	var cp Config
	_ = json.Unmarshal(raw, &cp)
	return cp
}

func (s *Store) Update(next Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	PreserveRedactedSecrets(&s.cfg, &next)
	if err := next.Validate(); err != nil {
		return err
	}
	s.cfg = next
	return s.saveLocked()
}

func (s *Store) saveLocked() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o750); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return AtomicWriteFile(s.path, data, 0o600)
}

// AtomicWriteFile writes data to a temporary file in the same directory, fsyncs it,
// and renames it over path so sudden power loss cannot corrupt the target file.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, perm)
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	if runtime.GOOS != "windows" {
		if d, err := os.Open(dir); err == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}
