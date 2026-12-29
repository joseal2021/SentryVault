package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"sentryvault/internal/config"
	"sentryvault/internal/gadget"
	"sentryvault/internal/logging"
	"sentryvault/internal/media"
	"sentryvault/internal/notify"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/syncer"
	"sentryvault/internal/uploader"
	"sentryvault/internal/wifi"
)

func TestWebServerEndpoints(t *testing.T) {
	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true

	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	logger := logging.NewRingLogger(50, io.Discard)
	eng := syncer.NewEngine(
		store,
		ledger,
		gadget.NewMockController("mock"),
		storage.NewMockMounter(filepath.Join(dir, "media")),
		wifi.NewMockMonitor("HomeWiFi"),
		uploader.NewMockUploader(filepath.Join(dir, "backups")),
		notify.NewDispatcher(nil),
		logger,
	)

	srv := NewServer(store, ledger, eng, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Dashboard HTML
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "SentryVault") {
		t.Fatalf("unexpected root response: status=%d", resp.StatusCode)
	}

	// 2. Status JSON
	resp, err = http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var snap syncer.StatusSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !snap.MockMode || snap.DeviceName != "SentryVault" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// 3. Config update via PUT
	cfg := store.Get()
	cfg.Device.Name = "Model3-Vault"
	raw, _ := json.Marshal(cfg)
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/config", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/config returned %d", resp.StatusCode)
	}
	if store.Get().Device.Name != "Model3-Vault" {
		t.Fatalf("expected updated device name, got %q", store.Get().Device.Name)
	}

	// 4. Captive portal redirect when Wi-Fi setup hotspot is active
	mockMon := wifi.NewMockMonitor("")
	mockMon.SetState(false, "")
	wifiMgr := wifi.NewManager(store, mockMon, wifi.NewMockProvisioner(mockMon), logger)
	srv.SetWiFiManager(wifiMgr)
	if err := wifiMgr.StartHotspot(context.Background()); err != nil {
		t.Fatal(err)
	}

	noRedirectClient := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err = noRedirectClient.Get(ts.URL + "/hotspot-detect.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasSuffix(resp.Header.Get("Location"), "/setup") {
		t.Fatalf("expected captive portal redirect to /setup, got status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Setup page itself must return 200 OK
	resp, err = http.Get(ts.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	setupBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(setupBody), "SentryVault Wi-Fi Setup") {
		t.Fatalf("unexpected /setup response: status=%d", resp.StatusCode)
	}

	// Stop hotspot and verify diagnostics + speedtest endpoints
	_ = wifiMgr.StopHotspot(context.Background())

	resp, err = http.Get(ts.URL + "/api/diagnostics")
	if err != nil {
		t.Fatal(err)
	}
	diagBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(diagBody), "sync_runs") {
		t.Fatalf("unexpected diagnostics response: status=%d", resp.StatusCode)
	}

	// 5. YouTube Music Search & Playlist API
	plStore, err := media.NewYTPlaylistStore(filepath.Join(dir, "yt_playlists.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfgMock := store.Get()
	cfgMock.Media.YtDlpBinary = "nonexistent-ytdlp-test"
	_ = store.Update(cfgMock)
	srv.SetYTGrabber(media.NewYTAutoGrabber(store, plStore, logger))

	resp, err = http.Post(ts.URL+"/api/media/yt/search", "application/json", strings.NewReader(`{"query":"Daft Punk"}`))
	if err != nil {
		t.Fatal(err)
	}
	searchBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(searchBody), "Daft Punk") {
		t.Fatalf("unexpected yt search response: status=%d body=%s", resp.StatusCode, string(searchBody))
	}

	// 6. Audiobookshelf Auto-Grab Demo API
	absStore, err := media.NewABSStore(filepath.Join(dir, "abs.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.SetABSGrabber(media.NewABSAutoGrabber(store, absStore, nil, logger))

	resp, err = http.Post(ts.URL+"/api/media/abs/connect", "application/json", strings.NewReader(`{"server_url":"demo","api_key":"demo"}`))
	if err != nil {
		t.Fatal(err)
	}
	absBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(absBody), "Demo Audiobooks") {
		t.Fatalf("unexpected abs connect response: status=%d body=%s", resp.StatusCode, string(absBody))
	}
}
