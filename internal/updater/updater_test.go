package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

func TestIsNewerVersion(t *testing.T) {
	if !IsNewerVersion("v0.1.0", "v0.2.0") {
		t.Fatal("expected v0.2.0 > v0.1.0")
	}
	if !IsNewerVersion("dev", "v0.2.0") {
		t.Fatal("expected v0.2.0 > dev")
	}
	if IsNewerVersion("v0.2.0", "v0.2.0") {
		t.Fatal("expected equal versions not newer")
	}
	if IsNewerVersion("v0.3.0", "v0.2.9") {
		t.Fatal("expected v0.2.9 < v0.3.0")
	}
}

func TestCheckGitHubRelease(t *testing.T) {
	wantAsset := ExpectedAssetName(runtime.GOOS, runtime.GOARCH)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer pat-123" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v0.2.0",
			"name":         "SentryVault v0.2.0",
			"body":         "Mercury UI + Auto-Grab Studio",
			"html_url":     "https://github.com/joseal2021/SentryVault/releases/tag/v0.2.0",
			"published_at": "2026-12-29T10:00:00Z",
			"assets": []map[string]any{
				{
					"name":                 wantAsset,
					"size":                 7500000,
					"url":                  "https://api.github.com/repos/joseal2021/SentryVault/releases/assets/1",
					"browser_download_url": "https://github.com/joseal2021/SentryVault/releases/download/v0.2.0/" + wantAsset,
				},
				{
					"name":                 "SHA256SUMS",
					"size":                 256,
					"url":                  "https://api.github.com/repos/joseal2021/SentryVault/releases/assets/2",
					"browser_download_url": "https://github.com/joseal2021/SentryVault/releases/download/v0.2.0/SHA256SUMS",
				},
			},
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Update.Repo = "joseal2021/SentryVault"
	defaults.Update.GitHubToken = "pat-123"
	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}

	up := New("v0.1.0", store, srv.Client(), logging.NewRingLogger(50, io.Discard))
	up.apiBase = srv.URL

	info, err := up.Check(context.Background())
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if !info.UpdateAvailable || info.LatestVersion != "v0.2.0" || info.AssetSize != 7500000 || !info.ChecksumAvailable {
		t.Fatalf("unexpected release info: %+v", info)
	}
}

func TestParseSHA256Sums(t *testing.T) {
	manifest := `
e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  sentryvault-linux-arm64
0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef *dist/sentryvault-windows-amd64.exe
`
	h1, err := ParseSHA256Sums(manifest, "sentryvault-linux-arm64")
	if err != nil || h1 != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" {
		t.Fatalf("unexpected arm64 hash: %q err=%v", h1, err)
	}
	h2, err := ParseSHA256Sums(manifest, "sentryvault-windows-amd64.exe")
	if err != nil || h2 != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("unexpected windows hash: %q err=%v", h2, err)
	}
	if _, err := ParseSHA256Sums(manifest, "missing-asset"); err == nil {
		t.Fatal("expected error for missing asset")
	}
}

func TestUpdateYtDlpWithSHA256(t *testing.T) {
	wantAsset := ExpectedYtDlpAssetName(runtime.GOOS, runtime.GOARCH)
	fakePayload := bytes.Repeat([]byte("YTDLP-TEST-BIN-"), 10000) // ~150 KB
	sum := sha256.Sum256(fakePayload)
	sumHex := hex.EncodeToString(sum[:])

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/yt-dlp/yt-dlp/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "2026.12.28",
				"assets": []map[string]any{
					{"name": wantAsset, "browser_download_url": srvURL + "/dl/" + wantAsset},
					{"name": "SHA2-256SUMS", "browser_download_url": srvURL + "/dl/SHA2-256SUMS"},
				},
			})
		case "/dl/" + wantAsset:
			_, _ = w.Write(fakePayload)
		case "/dl/SHA2-256SUMS":
			_, _ = w.Write([]byte(sumHex + "  " + wantAsset + "\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}

	up := New("v0.3.0", store, srv.Client(), logging.NewRingLogger(50, io.Discard))
	up.apiBase = srv.URL

	st, err := up.UpdateYtDlp(context.Background())
	if err != nil {
		t.Fatalf("UpdateYtDlp failed: %v", err)
	}
	if st.LatestVersion != "2026.12.28" || st.VerifiedSHA256 != sumHex {
		t.Fatalf("unexpected yt-dlp info: %+v", st)
	}
	if _, err := os.Stat(st.PersistentPath); err != nil {
		t.Fatalf("expected persistent yt-dlp binary at %s: %v", st.PersistentPath, err)
	}
}
