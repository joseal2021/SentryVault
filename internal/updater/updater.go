package updater

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

type ReleaseInfo struct {
	CurrentVersion     string `json:"current_version"`
	LatestVersion      string `json:"latest_version"`
	UpdateAvailable    bool   `json:"update_available"`
	ReleaseName        string `json:"release_name"`
	ReleaseNotes       string `json:"release_notes"`
	ReleaseURL         string `json:"release_url"`
	PublishedAt        string `json:"published_at"`
	AssetName          string `json:"asset_name"`
	AssetSize          int64  `json:"asset_size"`
	ChecksumAvailable  bool   `json:"checksum_available"`
	VerifiedSHA256     string `json:"verified_sha256,omitempty"`
	AssetAPIURL        string `json:"-"`
	AssetBrowserURL    string `json:"-"`
	ChecksumAPIURL     string `json:"-"`
	ChecksumBrowserURL string `json:"-"`
}

var validGitHubRepoRe = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)

// Updater checks GitHub Releases (supporting both public repos and private repos via PAT)
// and atomically replaces the running SentryVault binary with zero downtime on Pi Zero 2 W.
type Updater struct {
	currentVersion string
	apiBase        string
	store          *config.Store
	client         *http.Client
	logger         *logging.RingLogger
	onRestart      func()
	opMu           sync.Mutex
}

func New(currentVersion string, store *config.Store, client *http.Client, logger *logging.RingLogger) *Updater {
	if currentVersion == "" {
		currentVersion = "dev"
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	return &Updater{
		currentVersion: currentVersion,
		apiBase:        "https://api.github.com",
		store:          store,
		client:         client,
		logger:         logger,
	}
}

func (u *Updater) SetRestartFunc(fn func()) {
	u.onRestart = fn
}

func (u *Updater) CurrentVersion() string {
	return u.currentVersion
}

// ExpectedAssetName returns the GitHub Release asset name matching the current OS/architecture.
func ExpectedAssetName(goos, goarch string) string {
	switch {
	case goos == "linux" && goarch == "arm64":
		return "sentryvault-linux-arm64"
	case goos == "linux" && goarch == "arm":
		return "sentryvault-linux-armv7"
	case goos == "windows" && goarch == "amd64":
		return "sentryvault-windows-amd64.exe"
	default:
		return fmt.Sprintf("sentryvault-%s-%s", goos, goarch)
	}
}

func (u *Updater) validateDownloadURL(rawURL string) error {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("invalid download URL %q", rawURL)
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())

	isGitHubHost := host == "github.com" ||
		host == "api.github.com" ||
		strings.HasSuffix(host, ".github.com") ||
		strings.HasSuffix(host, ".githubusercontent.com")

	if isGitHubHost {
		if scheme != "https" {
			return fmt.Errorf("refusing non-HTTPS GitHub URL %q", rawURL)
		}
		return nil
	}

	// Allow custom test server host only when apiBase was explicitly overridden away from api.github.com
	if base, bErr := url.Parse(u.apiBase); bErr == nil && !strings.EqualFold(base.Hostname(), "api.github.com") {
		if strings.EqualFold(parsed.Host, base.Host) && (scheme == "http" || scheme == "https") {
			return nil
		}
	}

	return fmt.Errorf("refusing download from untrusted host %q", parsed.Host)
}

func fsyncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

// Check queries GitHub's latest release API for the configured repo.
func (u *Updater) Check(ctx context.Context) (ReleaseInfo, error) {
	cfg := u.store.Get()
	repo := strings.Trim(strings.TrimSpace(cfg.Update.Repo), "/")
	if !validGitHubRepoRe.MatchString(repo) || strings.Contains(repo, "..") {
		return ReleaseInfo{}, errors.New("update.repo must be in owner/repo format (e.g. joseal2021/SentryVault)")
	}

	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(u.apiBase, "/"), repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ReleaseInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "SentryVault/"+u.currentVersion)
	if tok := strings.TrimSpace(cfg.Update.GitHubToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := u.client.Do(req)
	if err != nil {
		return ReleaseInfo{}, fmt.Errorf("check GitHub releases: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		if strings.TrimSpace(cfg.Update.GitHubToken) == "" {
			return ReleaseInfo{}, fmt.Errorf("release not found for %s (if this is a private repo, add a read-only GitHub Token in Settings)", repo)
		}
		return ReleaseInfo{}, fmt.Errorf("no releases found for %s (verify repo name and token permissions)", repo)
	}
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return ReleaseInfo{}, fmt.Errorf("GitHub API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var ghRel struct {
		TagName     string `json:"tag_name"`
		Name        string `json:"name"`
		Body        string `json:"body"`
		HTMLURL     string `json:"html_url"`
		PublishedAt string `json:"published_at"`
		Assets      []struct {
			Name               string `json:"name"`
			Size               int64  `json:"size"`
			URL                string `json:"url"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ghRel); err != nil {
		return ReleaseInfo{}, fmt.Errorf("parse GitHub release: %w", err)
	}

	wantAsset := ExpectedAssetName(runtime.GOOS, runtime.GOARCH)
	info := ReleaseInfo{
		CurrentVersion:  u.currentVersion,
		LatestVersion:   ghRel.TagName,
		UpdateAvailable: IsNewerVersion(u.currentVersion, ghRel.TagName),
		ReleaseName:     ghRel.Name,
		ReleaseNotes:    ghRel.Body,
		ReleaseURL:      ghRel.HTMLURL,
		PublishedAt:     ghRel.PublishedAt,
		AssetName:       wantAsset,
	}

	for _, a := range ghRel.Assets {
		switch a.Name {
		case wantAsset:
			info.AssetSize = a.Size
			info.AssetAPIURL = a.URL
			info.AssetBrowserURL = a.BrowserDownloadURL
		case "SHA256SUMS", "checksums.txt":
			info.ChecksumAvailable = true
			info.ChecksumAPIURL = a.URL
			info.ChecksumBrowserURL = a.BrowserDownloadURL
		}
	}

	return info, nil
}

// Apply downloads the matching release binary, verifies its SHA-256 checksum (fail-closed)
// and binary magic header (ELF on Linux, MZ on Windows), atomically swaps the executable on disk
// while keeping a .bak rollback copy, and schedules a clean restart.
func (u *Updater) Apply(ctx context.Context) (ReleaseInfo, error) {
	if !u.opMu.TryLock() {
		return ReleaseInfo{}, errors.New("another update is already in progress")
	}
	defer u.opMu.Unlock()

	info, err := u.Check(ctx)
	if err != nil {
		return ReleaseInfo{}, err
	}
	if info.AssetAPIURL == "" && info.AssetBrowserURL == "" {
		return info, fmt.Errorf("release %s does not contain an asset named %q", info.LatestVersion, info.AssetName)
	}
	if !info.ChecksumAvailable {
		return info, fmt.Errorf("release %s does not publish SHA256SUMS — refusing unverified OTA update", info.LatestVersion)
	}

	exePath, err := os.Executable()
	if err != nil {
		return info, fmt.Errorf("resolve executable path: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		return info, fmt.Errorf("resolve executable symlinks: %w", err)
	}
	exePath = resolved

	cfg := u.store.Get()
	tok := strings.TrimSpace(cfg.Update.GitHubToken)

	// Fetch and parse expected SHA-256 before writing anything to disk
	expectedSHA, err := u.fetchExpectedSHA256(ctx, info, tok)
	if err != nil {
		return info, fmt.Errorf("fetch SHA256SUMS: %w", err)
	}

	// For private repos, download via the asset API URL with Accept: application/octet-stream
	dlURL := info.AssetBrowserURL
	useAPIHeader := false
	if tok != "" && info.AssetAPIURL != "" {
		dlURL = info.AssetAPIURL
		useAPIHeader = true
	}
	if err := u.validateDownloadURL(dlURL); err != nil {
		return info, err
	}

	if u.logger != nil {
		u.logger.Info("updater", "Downloading %s (%s, %.2f MB)...", info.LatestVersion, info.AssetName, float64(info.AssetSize)/(1024*1024))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return info, err
	}
	req.Header.Set("User-Agent", "SentryVault/"+u.currentVersion)
	if useAPIHeader {
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := u.client.Do(req)
	if err != nil {
		return info, fmt.Errorf("download release asset: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return info, fmt.Errorf("download HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	dir := filepath.Dir(exePath)
	tmpFile, err := os.CreateTemp(dir, ".sentryvault-update-*")
	if err != nil {
		return info, fmt.Errorf("create temp file in %s (is partition read-only?): %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), resp.Body)
	if err != nil {
		_ = tmpFile.Close()
		return info, fmt.Errorf("write downloaded binary: %w", err)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return info, err
	}
	if err := tmpFile.Close(); err != nil {
		return info, err
	}
	if written < 1024*1024 {
		return info, fmt.Errorf("downloaded file too small (%d bytes) — aborting update", written)
	}
	if info.AssetSize > 0 && written != info.AssetSize {
		return info, fmt.Errorf("downloaded size mismatch: expected %d bytes, got %d", info.AssetSize, written)
	}
	if err := validateBinaryHeader(tmpPath, runtime.GOOS); err != nil {
		return info, err
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return info, fmt.Errorf("SHA-256 checksum mismatch for %s: expected %s, got %s", info.AssetName, expectedSHA, actualSHA)
	}
	info.VerifiedSHA256 = actualSHA
	if u.logger != nil {
		u.logger.Info("updater", "Verified SHA-256 checksum for %s (%s...)", info.AssetName, actualSHA[:16])
	}
	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return info, err
	}

	// Keep a rollback backup of the current binary
	backupPath := exePath + ".bak"
	_ = os.Remove(backupPath)
	if runtime.GOOS == "windows" {
		// Windows locks running .exe in place, but allows renaming it out of the way
		if err := os.Rename(exePath, backupPath); err != nil {
			return info, fmt.Errorf("stage existing executable: %w", err)
		}
		if err := os.Rename(tmpPath, exePath); err != nil {
			_ = os.Rename(backupPath, exePath)
			return info, fmt.Errorf("swap executable: %w", err)
		}
	} else {
		// Hardlink current inode to .bak before atomic rename so rollback always exists on Linux
		_ = os.Link(exePath, backupPath)
		if err := os.Rename(tmpPath, exePath); err != nil {
			return info, fmt.Errorf("atomic swap %s: %w", exePath, err)
		}
		fsyncDir(dir)
	}
	cleanup = false

	if u.logger != nil {
		u.logger.Info("updater", "Successfully updated to %s (%s) — restarting daemon...", info.LatestVersion, exePath)
	}

	if u.onRestart != nil {
		go func() {
			time.Sleep(1200 * time.Millisecond)
			u.onRestart()
		}()
	}
	return info, nil
}

func (u *Updater) fetchExpectedSHA256(ctx context.Context, info ReleaseInfo, tok string) (string, error) {
	sumURL := info.ChecksumBrowserURL
	useAPIHeader := false
	if tok != "" && info.ChecksumAPIURL != "" {
		sumURL = info.ChecksumAPIURL
		useAPIHeader = true
	}
	if err := u.validateDownloadURL(sumURL); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sumURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "SentryVault/"+u.currentVersion)
	if useAPIHeader {
		req.Header.Set("Accept", "application/octet-stream")
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("SHA256SUMS HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return "", err
	}
	return ParseSHA256Sums(string(body), info.AssetName)
}

// ParseSHA256Sums extracts the expected 64-character hex SHA-256 digest for assetName
// from a standard sha256sum manifest (supporting optional '*' binary mode or leading path).
func ParseSHA256Sums(manifest, assetName string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(manifest))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(fields[0])
		name := strings.TrimPrefix(fields[1], "*")
		name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
		if name == assetName {
			if len(hash) != 64 {
				return "", fmt.Errorf("invalid SHA-256 length for %s", assetName)
			}
			if _, err := hex.DecodeString(hash); err != nil {
				return "", fmt.Errorf("invalid SHA-256 hex for %s", assetName)
			}
			return hash, nil
		}
	}
	return "", fmt.Errorf("asset %q not listed in SHA256SUMS", assetName)
}

func validateBinaryHeader(path, goos string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return errors.New("downloaded binary truncated")
	}
	if goos == "linux" && !(magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F') {
		return errors.New("downloaded file is not a valid Linux ELF executable")
	}
	if goos == "windows" && !(magic[0] == 'M' && magic[1] == 'Z') {
		return errors.New("downloaded file is not a valid Windows PE executable")
	}
	return nil
}

// IsNewerVersion compares semantic version tags like "v0.1.0" vs "v0.2.0".
func IsNewerVersion(current, latest string) bool {
	c := parseSemver(current)
	l := parseSemver(latest)
	if l == nil {
		return false
	}
	if c == nil {
		// "dev" builds always report a real release tag as available
		return strings.TrimSpace(latest) != "" && strings.TrimSpace(current) != strings.TrimSpace(latest)
	}
	for i := 0; i < 3; i++ {
		if l[i] > c[i] {
			return true
		}
		if l[i] < c[i] {
			return false
		}
	}
	return false
}

func parseSemver(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if idx := strings.IndexAny(v, "-+"); idx > 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return nil
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		nums[i] = n
	}
	return nums
}
