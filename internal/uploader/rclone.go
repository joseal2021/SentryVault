package uploader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/storage"
)

type Progress struct {
	DestinationID   string  `json:"destination_id"`
	DestinationName string  `json:"destination_name"`
	EventKey        string  `json:"event_key"`
	BytesDone       int64   `json:"bytes_done"`
	BytesTotal      int64   `json:"bytes_total"`
	Percent         float64 `json:"percent"`
	SpeedBytesPerS  float64 `json:"speed_bytes_per_s"`
}

type Uploader interface {
	SyncEvent(ctx context.Context, cfg config.Config, dest config.Destination, ev storage.ClipEvent, onProgress func(Progress)) error
	TestDestination(ctx context.Context, cfg config.Config, dest config.Destination) error
}

// ObscureFunc obscures plaintext passwords using `rclone obscure`.
type ObscureFunc func(ctx context.Context, plain string) (string, error)

// RcloneUploader generates an isolated rclone.conf and executes rclone copy/lsd commands.
type RcloneUploader struct {
	obscure ObscureFunc
}

func NewRcloneUploader() *RcloneUploader {
	return &RcloneUploader{}
}

func NewRcloneUploaderWithObscure(fn ObscureFunc) *RcloneUploader {
	return &RcloneUploader{obscure: fn}
}

func (u *RcloneUploader) obscurePassword(ctx context.Context, binary, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	if u.obscure != nil {
		return u.obscure(ctx, plain)
	}
	if binary == "" {
		binary = "rclone"
	}
	// Pass plaintext password on stdin ("-") so leading '-' is never parsed as a flag
	// and the secret never appears in /proc/<pid>/cmdline.
	cmd := exec.CommandContext(ctx, binary, "obscure", "-")
	cmd.Stdin = strings.NewReader(plain)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("rclone obscure failed (is rclone installed?): %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

var (
	nonAlphaNum         = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)
	validRcloneKeyRe    = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	validRcloneBwLimRe  = regexp.MustCompile(`^[0-9A-Za-z.:/,\s-]+$`)
	blockedRcloneTypes  = map[string]bool{"local": true, "alias": true, "combine": true, "union": true}
	blockedRcloneOptKey = map[string]bool{
		"ssh":              true,
		"server_command":   true,
		"shell_type":       true,
		"proxy_command":    true,
		"command":          true,
		"rclone_command":   true,
		"external_command": true,
		"config_file":      true,
		"key_file":         true,
		"sftp_key_file":    true,
		"env_auth":         true,
	}
)

func validateINIValue(field, val string) error {
	if strings.ContainsAny(val, "\r\n\x00") {
		return fmt.Errorf("invalid %s: must not contain newlines or control characters", field)
	}
	return nil
}

func resolveRcloneConfigDir(cfg config.Config) string {
	if p := strings.TrimSpace(cfg.Sync.RcloneConfigPath); p != "" {
		dir := filepath.Dir(p)
		if dir != "" && dir != "." {
			return dir
		}
	}
	dataDir := strings.TrimSpace(cfg.Device.DataDir)
	if dataDir == "" {
		dataDir = "/data"
	}
	return filepath.Join(dataDir, "config")
}

func RemoteName(destID string) string {
	clean := nonAlphaNum.ReplaceAllString(destID, "_")
	if clean == "" {
		clean = "remote"
	}
	return "sv_" + clean
}

// RemoteRoot returns the rclone remote root path for a destination (e.g. "sv_nas:backups/teslacam").
func RemoteRoot(dest config.Destination) string {
	remote := RemoteName(dest.ID)
	rel := strings.Trim(strings.ReplaceAll(dest.RemotePath, "\\", "/"), "/")

	switch dest.Type {
	case config.DestSMB:
		share := ""
		if dest.SMB != nil {
			share = strings.Trim(dest.SMB.Share, "/")
		}
		if rel != "" {
			return fmt.Sprintf("%s:%s/%s", remote, share, rel)
		}
		return fmt.Sprintf("%s:%s", remote, share)
	case config.DestS3:
		bucket := ""
		if dest.S3 != nil {
			bucket = strings.Trim(dest.S3.Bucket, "/")
		}
		if rel != "" {
			return fmt.Sprintf("%s:%s/%s", remote, bucket, rel)
		}
		return fmt.Sprintf("%s:%s", remote, bucket)
	default:
		return fmt.Sprintf("%s:%s", remote, rel)
	}
}

func RemoteEventTarget(dest config.Destination, eventKey string) string {
	root := strings.TrimRight(RemoteRoot(dest), "/")
	key := strings.TrimLeft(strings.ReplaceAll(eventKey, "\\", "/"), "/")
	if strings.HasSuffix(root, ":") {
		return root + key
	}
	return root + "/" + key
}

// BuildRcloneConfig renders an INI-format rclone.conf section for dest, rejecting
// INI newline/control-character injection and dangerous custom backend directives.
func (u *RcloneUploader) BuildRcloneConfig(ctx context.Context, cfg config.Config, dest config.Destination) (string, error) {
	confStr, _, err := u.buildRcloneConfigInternal(ctx, cfg, dest, false)
	return confStr, err
}

func (u *RcloneUploader) buildRcloneConfigInternal(ctx context.Context, cfg config.Config, dest config.Destination, ephemeralKey bool) (string, string, error) {
	var b strings.Builder
	var tempKeyFile string
	remote := RemoteName(dest.ID)
	fmt.Fprintf(&b, "[%s]\n", remote)

	writeKV := func(k, v string) error {
		if err := validateINIValue(k, v); err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s = %s\n", k, v)
		return nil
	}

	switch dest.Type {
	case config.DestSMB:
		if dest.SMB == nil {
			return "", "", errors.New("missing smb config")
		}
		b.WriteString("type = smb\n")
		if err := writeKV("host", strings.TrimSpace(dest.SMB.Host)); err != nil {
			return "", "", err
		}
		if dest.SMB.Port > 0 {
			fmt.Fprintf(&b, "port = %d\n", dest.SMB.Port)
		}
		if dest.SMB.Username != "" {
			if err := writeKV("user", dest.SMB.Username); err != nil {
				return "", "", err
			}
		}
		if dest.SMB.Domain != "" {
			if err := writeKV("domain", dest.SMB.Domain); err != nil {
				return "", "", err
			}
		}
		if dest.SMB.Password != "" {
			obs, err := u.obscurePassword(ctx, cfg.Sync.RcloneBinary, dest.SMB.Password)
			if err != nil {
				return "", "", err
			}
			if err := writeKV("pass", obs); err != nil {
				return "", "", err
			}
		}

	case config.DestSFTP:
		if dest.SFTP == nil {
			return "", "", errors.New("missing sftp config")
		}
		b.WriteString("type = sftp\n")
		if err := writeKV("host", strings.TrimSpace(dest.SFTP.Host)); err != nil {
			return "", "", err
		}
		port := dest.SFTP.Port
		if port <= 0 {
			port = 22
		}
		fmt.Fprintf(&b, "port = %d\n", port)
		if err := writeKV("user", dest.SFTP.Username); err != nil {
			return "", "", err
		}
		if dest.SFTP.Password != "" {
			obs, err := u.obscurePassword(ctx, cfg.Sync.RcloneBinary, dest.SFTP.Password)
			if err != nil {
				return "", "", err
			}
			if err := writeKV("pass", obs); err != nil {
				return "", "", err
			}
		}
		keyFile := dest.SFTP.KeyFile
		if dest.SFTP.KeyPEM != "" {
			keyDir := filepath.Join(resolveRcloneConfigDir(cfg), "keys")
			if err := os.MkdirAll(keyDir, 0o700); err != nil {
				return "", "", fmt.Errorf("create sftp key dir: %w", err)
			}
			if ephemeralKey {
				kf, err := os.CreateTemp(keyDir, ".key-*.pem")
				if err != nil {
					return "", "", fmt.Errorf("create temp sftp key file: %w", err)
				}
				keyFile = kf.Name()
				if _, err := kf.WriteString(dest.SFTP.KeyPEM); err != nil {
					_ = kf.Close()
					_ = os.Remove(keyFile)
					return "", "", fmt.Errorf("write temp sftp key file: %w", err)
				}
				if err := kf.Close(); err != nil {
					_ = os.Remove(keyFile)
					return "", "", fmt.Errorf("close temp sftp key file: %w", err)
				}
				_ = os.Chmod(keyFile, 0o600)
				tempKeyFile = keyFile
			} else {
				keyFile = filepath.Join(keyDir, remote+".pem")
				if err := config.AtomicWriteFile(keyFile, []byte(dest.SFTP.KeyPEM), 0o600); err != nil {
					return "", "", fmt.Errorf("write sftp key file: %w", err)
				}
			}
		}
		if keyFile != "" {
			if err := writeKV("key_file", keyFile); err != nil {
				if tempKeyFile != "" {
					_ = os.Remove(tempKeyFile)
				}
				return "", "", err
			}
		}
		if dest.SFTP.Passphrase != "" {
			obs, err := u.obscurePassword(ctx, cfg.Sync.RcloneBinary, dest.SFTP.Passphrase)
			if err != nil {
				if tempKeyFile != "" {
					_ = os.Remove(tempKeyFile)
				}
				return "", "", err
			}
			if err := writeKV("key_file_pass", obs); err != nil {
				if tempKeyFile != "" {
					_ = os.Remove(tempKeyFile)
				}
				return "", "", err
			}
		}

	case config.DestGDrive:
		if dest.GDrive == nil {
			return "", "", errors.New("missing gdrive config")
		}
		b.WriteString("type = drive\n")
		b.WriteString("scope = drive\n")
		if dest.GDrive.ClientID != "" {
			if err := writeKV("client_id", dest.GDrive.ClientID); err != nil {
				return "", "", err
			}
		}
		if dest.GDrive.ClientSecret != "" {
			if err := writeKV("client_secret", dest.GDrive.ClientSecret); err != nil {
				return "", "", err
			}
		}
		if dest.GDrive.TokenJSON != "" {
			compact := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(dest.GDrive.TokenJSON), "\r", ""), "\n", "")
			if err := writeKV("token", compact); err != nil {
				return "", "", err
			}
		}
		if dest.GDrive.RootFolderID != "" {
			if err := writeKV("root_folder_id", dest.GDrive.RootFolderID); err != nil {
				return "", "", err
			}
		}
		if dest.GDrive.TeamDriveID != "" {
			if err := writeKV("team_drive", dest.GDrive.TeamDriveID); err != nil {
				return "", "", err
			}
		}

	case config.DestS3:
		if dest.S3 == nil {
			return "", "", errors.New("missing s3 config")
		}
		b.WriteString("type = s3\n")
		provider := dest.S3.Provider
		if provider == "" {
			provider = "Other"
		}
		if err := writeKV("provider", provider); err != nil {
			return "", "", err
		}
		b.WriteString("env_auth = false\n")
		if err := writeKV("access_key_id", dest.S3.AccessKeyID); err != nil {
			return "", "", err
		}
		if err := writeKV("secret_access_key", dest.S3.SecretAccessKey); err != nil {
			return "", "", err
		}
		if dest.S3.Region != "" {
			if err := writeKV("region", dest.S3.Region); err != nil {
				return "", "", err
			}
		}
		if dest.S3.Endpoint != "" {
			if err := writeKV("endpoint", dest.S3.Endpoint); err != nil {
				return "", "", err
			}
		}
		if dest.S3.ACL != "" {
			if err := writeKV("acl", dest.S3.ACL); err != nil {
				return "", "", err
			}
		}

	case config.DestCustomRclone:
		if dest.CustomRclone == nil {
			return "", "", errors.New("missing custom_rclone config")
		}
		backendType := strings.ToLower(strings.TrimSpace(dest.CustomRclone.BackendType))
		if !validRcloneKeyRe.MatchString(backendType) {
			return "", "", fmt.Errorf("invalid custom_rclone backend_type %q", dest.CustomRclone.BackendType)
		}
		if blockedRcloneTypes[backendType] {
			return "", "", fmt.Errorf("custom_rclone backend_type %q is not permitted", backendType)
		}
		if err := writeKV("type", backendType); err != nil {
			return "", "", err
		}
		for k, v := range dest.CustomRclone.Options {
			ck := strings.TrimSpace(k)
			if ck == "" {
				continue
			}
			if !validRcloneKeyRe.MatchString(ck) {
				return "", "", fmt.Errorf("invalid custom_rclone option key %q", ck)
			}
			if blockedRcloneOptKey[strings.ToLower(ck)] {
				return "", "", fmt.Errorf("custom_rclone option %q is not permitted", ck)
			}
			if err := writeKV(ck, strings.TrimSpace(v)); err != nil {
				return "", "", err
			}
		}

	default:
		return "", "", fmt.Errorf("unsupported destination type %q", dest.Type)
	}

	return b.String(), tempKeyFile, nil
}

// WriteTempRcloneConfig writes an isolated, per-invocation 0600 rclone config file
// (and any ephemeral SFTP PEM key) so concurrent syncs and destination tests never clobber
// each other or leak credentials on disk. Always call the returned cleanup func via defer.
func (u *RcloneUploader) WriteTempRcloneConfig(ctx context.Context, cfg config.Config, dest config.Destination) (string, func(), error) {
	confStr, tempKeyFile, err := u.buildRcloneConfigInternal(ctx, cfg, dest, true)
	if err != nil {
		return "", func() {}, err
	}
	confDir := resolveRcloneConfigDir(cfg)
	if err := os.MkdirAll(confDir, 0o750); err != nil {
		if tempKeyFile != "" {
			_ = os.Remove(tempKeyFile)
		}
		return "", func() {}, fmt.Errorf("create rclone config dir: %w", err)
	}
	f, err := os.CreateTemp(confDir, ".rclone-*.conf")
	if err != nil {
		if tempKeyFile != "" {
			_ = os.Remove(tempKeyFile)
		}
		return "", func() {}, fmt.Errorf("create temp rclone config: %w", err)
	}
	confPath := f.Name()
	if _, err := f.WriteString(confStr); err != nil {
		_ = f.Close()
		_ = os.Remove(confPath)
		if tempKeyFile != "" {
			_ = os.Remove(tempKeyFile)
		}
		return "", func() {}, fmt.Errorf("write temp rclone config: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(confPath)
		if tempKeyFile != "" {
			_ = os.Remove(tempKeyFile)
		}
		return "", func() {}, fmt.Errorf("close temp rclone config: %w", err)
	}
	_ = os.Chmod(confPath, 0o600)
	cleanup := func() {
		_ = os.Remove(confPath)
		if tempKeyFile != "" {
			_ = os.Remove(tempKeyFile)
		}
	}
	return confPath, cleanup, nil
}

func (u *RcloneUploader) SyncEvent(ctx context.Context, cfg config.Config, dest config.Destination, ev storage.ClipEvent, onProgress func(Progress)) error {
	confPath, cleanup, err := u.WriteTempRcloneConfig(ctx, cfg, dest)
	if err != nil {
		return err
	}
	defer cleanup()

	binary := cfg.Sync.RcloneBinary
	if binary == "" {
		binary = "rclone"
	}
	transfers := cfg.Sync.RcloneTransfers
	if transfers <= 0 {
		transfers = 2
	}

	target := RemoteEventTarget(dest, ev.Key)
	args := []string{
		"copy",
		"--config", confPath,
		"--transfers", strconv.Itoa(transfers),
		"--modify-window", "2s", // FAT32 has 2-second mtime resolution
		"--retries", "3",
		"--low-level-retries", "5",
		"--stats", "2s",
		"--use-json-log",
		"--log-level", "INFO",
	}
	if bw := strings.TrimSpace(cfg.Sync.BandwidthLimit); bw != "" && validRcloneBwLimRe.MatchString(bw) {
		args = append(args, "--bwlimit", bw)
	}
	args = append(args, "--", ev.AbsPath, target)

	cmd := exec.CommandContext(ctx, binary, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("rclone stderr pipe: %w", err)
	}
	var stdoutBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start rclone: %w", err)
	}

	var lastErrMsg string
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if p, ok := ParseRcloneJSONProgress(line, dest, ev); ok {
			if onProgress != nil {
				onProgress(p)
			}
			continue
		}
		var logLine struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		if json.Unmarshal([]byte(line), &logLine) == nil {
			if strings.EqualFold(logLine.Level, "error") && logLine.Msg != "" {
				lastErrMsg = logLine.Msg
			}
		} else if strings.TrimSpace(line) != "" {
			lastErrMsg = strings.TrimSpace(line)
		}
	}

	if err := cmd.Wait(); err != nil {
		if lastErrMsg != "" {
			return fmt.Errorf("rclone copy to %s failed: %w (%s)", dest.Name, err, lastErrMsg)
		}
		return fmt.Errorf("rclone copy to %s failed: %w", dest.Name, err)
	}

	if onProgress != nil {
		onProgress(Progress{
			DestinationID:   dest.ID,
			DestinationName: dest.Name,
			EventKey:        ev.Key,
			BytesDone:       ev.TotalBytes,
			BytesTotal:      ev.TotalBytes,
			Percent:         100,
		})
	}
	return nil
}

func (u *RcloneUploader) TestDestination(ctx context.Context, cfg config.Config, dest config.Destination) error {
	confPath, cleanup, err := u.WriteTempRcloneConfig(ctx, cfg, dest)
	if err != nil {
		return err
	}
	defer cleanup()

	binary := cfg.Sync.RcloneBinary
	if binary == "" {
		binary = "rclone"
	}

	testCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	root := RemoteRoot(dest)
	cmd := exec.CommandContext(testCtx, binary, "lsd", "--config", confPath, "--max-depth", "1", "--", root)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("connection test to %s failed: %w (%s)", dest.Name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

type rcloneJSONLog struct {
	Stats *struct {
		Bytes      int64   `json:"bytes"`
		TotalBytes int64   `json:"totalBytes"`
		Speed      float64 `json:"speed"`
	} `json:"stats"`
}

func ParseRcloneJSONProgress(line string, dest config.Destination, ev storage.ClipEvent) (Progress, bool) {
	var parsed rcloneJSONLog
	if err := json.Unmarshal([]byte(line), &parsed); err != nil || parsed.Stats == nil {
		return Progress{}, false
	}
	total := parsed.Stats.TotalBytes
	if total <= 0 {
		total = ev.TotalBytes
	}
	pct := 0.0
	if total > 0 {
		pct = float64(parsed.Stats.Bytes) / float64(total) * 100.0
		if pct > 100 {
			pct = 100
		}
	}
	return Progress{
		DestinationID:   dest.ID,
		DestinationName: dest.Name,
		EventKey:        ev.Key,
		BytesDone:       parsed.Stats.Bytes,
		BytesTotal:      total,
		Percent:         pct,
		SpeedBytesPerS:  parsed.Stats.Speed,
	}, true
}

// MockUploader simulates cloud/NAS uploads locally into a backup directory on Windows/dev hosts.
type MockUploader struct {
	BackupDir string
}

func NewMockUploader(backupDir string) *MockUploader {
	return &MockUploader{BackupDir: backupDir}
}

func (m *MockUploader) SyncEvent(ctx context.Context, _ config.Config, dest config.Destination, ev storage.ClipEvent, onProgress func(Progress)) error {
	targetDir := filepath.Join(m.BackupDir, dest.ID, filepath.FromSlash(ev.Key))
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}

	entries, err := os.ReadDir(ev.AbsPath)
	if err != nil {
		return err
	}

	var copied int64
	for _, e := range entries {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if e.IsDir() {
			continue
		}
		srcPath := filepath.Join(ev.AbsPath, e.Name())
		dstPath := filepath.Join(targetDir, e.Name())
		n, err := copyFile(srcPath, dstPath)
		if err != nil {
			return err
		}
		copied += n
		if onProgress != nil {
			pct := 100.0
			if ev.TotalBytes > 0 {
				pct = float64(copied) / float64(ev.TotalBytes) * 100.0
			}
			onProgress(Progress{
				DestinationID:   dest.ID,
				DestinationName: dest.Name,
				EventKey:        ev.Key,
				BytesDone:       copied,
				BytesTotal:      ev.TotalBytes,
				Percent:         pct,
				SpeedBytesPerS:  12_500_000,
			})
		}
	}
	return nil
}

func (m *MockUploader) TestDestination(_ context.Context, _ config.Config, dest config.Destination) error {
	return dest.Validate()
}

func copyFile(src, dst string) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer out.Close()

	return io.Copy(out, in)
}
