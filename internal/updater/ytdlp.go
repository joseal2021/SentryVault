package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"sentryvault/internal/media"
)

type YtDlpInfo struct {
	Installed      bool   `json:"installed"`
	Path           string `json:"path"`
	PersistentPath string `json:"persistent_path"`
	Version        string `json:"version"`
	LatestVersion  string `json:"latest_version,omitempty"`
	VerifiedSHA256 string `json:"verified_sha256,omitempty"`
}

// ExpectedYtDlpAssetName returns the official yt-dlp GitHub release asset for the current OS/arch.
func ExpectedYtDlpAssetName(goos, goarch string) string {
	switch {
	case goos == "linux" && goarch == "arm64":
		return "yt-dlp_linux_aarch64"
	case goos == "linux" && goarch == "arm":
		return "yt-dlp_linux_armv7l"
	case goos == "linux" && goarch == "amd64":
		return "yt-dlp_linux"
	case goos == "windows" && goarch == "amd64":
		return "yt-dlp.exe"
	case goos == "darwin":
		return "yt-dlp_macos"
	default:
		return "yt-dlp"
	}
}

func (u *Updater) persistentYtDlpPath() string {
	cfg := u.store.Get()
	dataDir := strings.TrimSpace(cfg.Device.DataDir)
	if dataDir == "" {
		dataDir = "/data"
	}
	name := "yt-dlp"
	if runtime.GOOS == "windows" {
		name = "yt-dlp.exe"
	}
	return filepath.Join(dataDir, "bin", name)
}

// YtDlpStatus reports whether yt-dlp is installed, which path is active, and its version string.
func (u *Updater) YtDlpStatus(ctx context.Context) YtDlpInfo {
	cfg := u.store.Get()
	bin := media.ResolveYtDlpBinary(cfg)
	info := YtDlpInfo{
		Path:           bin,
		PersistentPath: u.persistentYtDlpPath(),
	}

	resolved, err := exec.LookPath(bin)
	if err != nil {
		return info
	}
	info.Installed = true
	info.Path = resolved

	vCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vCtx, resolved, "--version").CombinedOutput()
	if err == nil {
		info.Version = strings.TrimSpace(string(out))
	}
	return info
}

func validateYtDlpBinaryHeader(path, goos string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return fmt.Errorf("downloaded yt-dlp binary truncated")
	}
	if magic[0] == '#' && magic[1] == '!' {
		// Python zipapp yt-dlp release
		return nil
	}
	if goos == "linux" && magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F' {
		return nil
	}
	if goos == "windows" && magic[0] == 'M' && magic[1] == 'Z' {
		return nil
	}
	if goos == "darwin" && ((magic[0] == 0xcf && magic[1] == 0xfa && magic[2] == 0xed && magic[3] == 0xfe) ||
		(magic[0] == 0xfe && magic[1] == 0xed && magic[2] == 0xfa && magic[3] == 0xcf) ||
		(magic[0] == 0xca && magic[1] == 0xfe && magic[2] == 0xba && magic[3] == 0xbe)) {
		return nil
	}
	return fmt.Errorf("downloaded yt-dlp binary failed executable header check for %s", goos)
}

// UpdateYtDlp downloads the latest official yt-dlp release binary into <DataDir>/bin/yt-dlp,
// verifies its SHA-256 checksum against yt-dlp's SHA2-256SUMS manifest (fail-closed),
// validates its binary header, and atomically swaps it into place (surviving Read-Only RootFS reboots).
func (u *Updater) UpdateYtDlp(ctx context.Context) (YtDlpInfo, error) {
	if !u.opMu.TryLock() {
		return YtDlpInfo{}, fmt.Errorf("another update is already in progress")
	}
	defer u.opMu.Unlock()

	cfg := u.store.Get()
	tok := strings.TrimSpace(cfg.Update.GitHubToken)

	endpoint := fmt.Sprintf("%s/repos/yt-dlp/yt-dlp/releases/latest", strings.TrimRight(u.apiBase, "/"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return YtDlpInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "SentryVault/"+u.currentVersion)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := u.client.Do(req)
	if err != nil {
		return YtDlpInfo{}, fmt.Errorf("check yt-dlp releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return YtDlpInfo{}, fmt.Errorf("yt-dlp release API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}

	var ghRel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&ghRel); err != nil {
		return YtDlpInfo{}, fmt.Errorf("parse yt-dlp release: %w", err)
	}

	want := ExpectedYtDlpAssetName(runtime.GOOS, runtime.GOARCH)
	var binURL, fallbackURL, sumsURL, chosenName string
	for _, a := range ghRel.Assets {
		switch a.Name {
		case want:
			binURL = a.BrowserDownloadURL
			chosenName = a.Name
		case "yt-dlp":
			fallbackURL = a.BrowserDownloadURL
		case "SHA2-256SUMS":
			sumsURL = a.BrowserDownloadURL
		}
	}
	if binURL == "" && fallbackURL != "" {
		binURL = fallbackURL
		chosenName = "yt-dlp"
	}
	if binURL == "" {
		return YtDlpInfo{}, fmt.Errorf("yt-dlp release %s does not include asset %q", ghRel.TagName, want)
	}
	if sumsURL == "" {
		return YtDlpInfo{}, fmt.Errorf("yt-dlp release %s does not include SHA2-256SUMS — refusing unverified update", ghRel.TagName)
	}
	if err := u.validateDownloadURL(binURL); err != nil {
		return YtDlpInfo{}, err
	}
	if err := u.validateDownloadURL(sumsURL); err != nil {
		return YtDlpInfo{}, err
	}

	// Fetch and parse expected SHA-256 manifest before downloading the binary (fail-closed)
	sumReq, err := http.NewRequestWithContext(ctx, http.MethodGet, sumsURL, nil)
	if err != nil {
		return YtDlpInfo{}, err
	}
	sumReq.Header.Set("User-Agent", "SentryVault/"+u.currentVersion)
	sumResp, err := u.client.Do(sumReq)
	if err != nil {
		return YtDlpInfo{}, fmt.Errorf("fetch yt-dlp SHA2-256SUMS: %w", err)
	}
	defer sumResp.Body.Close()
	if sumResp.StatusCode >= 300 {
		return YtDlpInfo{}, fmt.Errorf("fetch yt-dlp SHA2-256SUMS HTTP %d", sumResp.StatusCode)
	}
	sumBody, err := io.ReadAll(io.LimitReader(sumResp.Body, 128*1024))
	if err != nil {
		return YtDlpInfo{}, fmt.Errorf("read yt-dlp SHA2-256SUMS: %w", err)
	}
	expectedSHA, err := ParseSHA256Sums(string(sumBody), chosenName)
	if err != nil {
		return YtDlpInfo{}, fmt.Errorf("verify yt-dlp SHA2-256SUMS: %w", err)
	}

	destPath := u.persistentYtDlpPath()
	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return YtDlpInfo{}, fmt.Errorf("create %s: %w", destDir, err)
	}

	if u.logger != nil {
		u.logger.Info("updater", "Downloading yt-dlp %s (%s) -> %s...", ghRel.TagName, chosenName, destPath)
	}

	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, binURL, nil)
	if err != nil {
		return YtDlpInfo{}, err
	}
	dlReq.Header.Set("User-Agent", "SentryVault/"+u.currentVersion)
	dlResp, err := u.client.Do(dlReq)
	if err != nil {
		return YtDlpInfo{}, fmt.Errorf("download yt-dlp: %w", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode >= 300 {
		return YtDlpInfo{}, fmt.Errorf("download yt-dlp HTTP %d", dlResp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(destDir, ".yt-dlp-update-*")
	if err != nil {
		return YtDlpInfo{}, fmt.Errorf("create temp yt-dlp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), dlResp.Body)
	if err != nil {
		_ = tmpFile.Close()
		return YtDlpInfo{}, fmt.Errorf("write yt-dlp binary: %w", err)
	}
	actualSHA := hex.EncodeToString(hasher.Sum(nil))
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return YtDlpInfo{}, err
	}
	if err := tmpFile.Close(); err != nil {
		return YtDlpInfo{}, err
	}
	if written < 100*1024 {
		return YtDlpInfo{}, fmt.Errorf("downloaded yt-dlp file unexpectedly small (%d bytes)", written)
	}
	if !strings.EqualFold(actualSHA, expectedSHA) {
		return YtDlpInfo{}, fmt.Errorf("yt-dlp SHA-256 mismatch: expected %s, got %s", expectedSHA, actualSHA)
	}
	if err := validateYtDlpBinaryHeader(tmpPath, runtime.GOOS); err != nil {
		return YtDlpInfo{}, err
	}

	if err := os.Chmod(tmpPath, 0o755); err != nil {
		return YtDlpInfo{}, err
	}
	if runtime.GOOS == "windows" {
		_ = os.Remove(destPath)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return YtDlpInfo{}, fmt.Errorf("install yt-dlp to %s: %w", destPath, err)
	}
	fsyncDir(destDir)
	cleanup = false

	// Atomically update /usr/local/bin/yt-dlp symlink on Linux when writable (best-effort)
	if runtime.GOOS == "linux" {
		tmpLink := "/usr/local/bin/.yt-dlp-link.tmp"
		_ = os.Remove(tmpLink)
		if os.Symlink(destPath, tmpLink) == nil {
			if os.Rename(tmpLink, "/usr/local/bin/yt-dlp") != nil {
				_ = os.Remove(tmpLink)
			}
		}
	}

	st := u.YtDlpStatus(ctx)
	st.LatestVersion = ghRel.TagName
	st.VerifiedSHA256 = actualSHA
	if st.Version == "" {
		st.Version = ghRel.TagName
	}
	if u.logger != nil {
		u.logger.Info("updater", "Updated yt-dlp to %s (%s)", st.Version, destPath)
	}
	return st, nil
}
