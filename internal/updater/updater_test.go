package updater

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
	if !info.UpdateAvailable || info.LatestVersion != "v0.2.0" || info.AssetSize != 7500000 {
		t.Fatalf("unexpected release info: %+v", info)
	}
}
