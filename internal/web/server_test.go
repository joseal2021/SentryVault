package web

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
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

	// Brand icon must remain accessible during captive portal mode (no redirect to /setup)
	resp, err = noRedirectClient.Get(ts.URL + "/icon.png")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /icon.png during captive portal, got %d", resp.StatusCode)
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

	// 7. Diagnostic ZIP bundle export (must redact secrets!)
	cfgSec := store.Get()
	cfgSec.Update.GitHubToken = "ghp_super_secret_token"
	_ = store.Update(cfgSec)

	resp, err = http.Get(ts.URL + "/api/diagnostics/bundle")
	if err != nil {
		t.Fatal(err)
	}
	zipBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "application/zip") {
		t.Fatalf("unexpected bundle response: status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("invalid zip bundle: %v", err)
	}
	foundFiles := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		foundFiles[f.Name] = string(b)
	}
	for _, want := range []string{"README.txt", "status.json", "config-redacted.json", "history.json", "logs.txt"} {
		if _, ok := foundFiles[want]; !ok {
			t.Fatalf("diagnostic bundle missing %s", want)
		}
	}
	if strings.Contains(foundFiles["config-redacted.json"], "ghp_super_secret_token") {
		t.Fatal("diagnostic bundle leaked unredacted secret!")
	}

	// 8. Optional Dashboard Password / PIN auth flow
	jar, _ := cookiejar.New(nil)
	authedClient := &http.Client{Jar: jar}

	// Enable password protection
	resp, err = authedClient.Post(ts.URL+"/api/auth/password", "application/json", strings.NewReader(`{"enabled":true,"new_password":"my-tesla-pin"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable auth failed: status=%d", resp.StatusCode)
	}

	// Unauthenticated client must get 401 on /api/status
	resp, err = http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", resp.StatusCode)
	}

	// Authenticated client (cookie set when enabling) succeeds
	resp, err = authedClient.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with session cookie, got %d", resp.StatusCode)
	}

	// Logout -> subsequent request returns 401
	resp, err = authedClient.Post(ts.URL+"/api/auth/logout", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = authedClient.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", resp.StatusCode)
	}

	// Wrong password rejected; right password unlocks
	resp, err = authedClient.Post(ts.URL+"/api/auth/login", "application/json", strings.NewReader(`{"password":"wrong"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong password, got %d", resp.StatusCode)
	}
	resp, err = authedClient.Post(ts.URL+"/api/auth/login", "application/json", strings.NewReader(`{"password":"my-tesla-pin"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on correct login, got %d", resp.StatusCode)
	}

	// Disable password protection
	resp, err = authedClient.Post(ts.URL+"/api/auth/password", "application/json", strings.NewReader(`{"enabled":false,"current_password":"my-tesla-pin"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable auth failed: status=%d", resp.StatusCode)
	}
	resp, err = http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after disabling auth, got %d", resp.StatusCode)
	}

	// 9. Viewer thumbnail + 4-angle ZIP export
	mediaRoot := filepath.Join(dir, "media")
	evDir := filepath.Join(mediaRoot, "TeslaCam", "SentryClips", "2026-12-30_10-00-00")
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(evDir, "event.json"), []byte(`{"timestamp":"2026-12-30T10:00:05","city":"Palo Alto","street":"Page Mill Rd","est_lat":"37.41","est_lon":"-122.14","reason":"sentry_aware_accel","camera":"0"}`), 0o644)
	_ = os.WriteFile(filepath.Join(evDir, "thumb.png"), []byte("\x89PNG\r\n\x1a\nfake"), 0o644)
	_ = os.WriteFile(filepath.Join(evDir, "2026-12-30_10-00-00-front.mp4"), make([]byte, 150*1024), 0o644)
	sm := storage.NewSnapshotManager(dir, "", "vfat")
	sm.SetMockViewerRoot(mediaRoot)
	eng.SetSnapshots(sm)

	resp, err = http.Get(ts.URL + "/api/viewer/thumb?key=SentryClips/2026-12-30_10-00-00")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on viewer thumb, got %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/viewer/export?key=SentryClips/2026-12-30_10-00-00&mode=zip")
	if err != nil {
		t.Fatal(err)
	}
	exportZip, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "application/zip") {
		t.Fatalf("unexpected viewer export zip response: status=%d", resp.StatusCode)
	}
	if _, err := zip.NewReader(bytes.NewReader(exportZip), int64(len(exportZip))); err != nil {
		t.Fatalf("invalid viewer export zip: %v", err)
	}

	// 10. Tesla Lock Chime & LightShow studio state endpoint
	resp, err = http.Get(ts.URL + "/api/media/tesla/state")
	if err != nil {
		t.Fatal(err)
	}
	teslaBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(teslaBody), "lock_chime") {
		t.Fatalf("unexpected tesla studio state: status=%d body=%s", resp.StatusCode, string(teslaBody))
	}

	// 11. PWA Web App Manifest
	resp, err = http.Get(ts.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	manBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(manBody), `"standalone"`) {
		t.Fatalf("unexpected manifest response: status=%d body=%s", resp.StatusCode, string(manBody))
	}

	// 12. Grabbed YouTube Track Audio Preview Streaming
	pl, err := plStore.CreatePlaylist("PreviewTest", "mp3", "192K", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = plStore.AddTracks(pl.ID, []media.SearchResult{{VideoID: "vid12345678", Title: "Test Song", Artist: "Tester"}})
	relAudio := "Playlists/PreviewTest/01 - Tester - Test Song.mp3"
	absAudio := filepath.Join(store.Get().Media.StagingDir, filepath.FromSlash(relAudio))
	if err := os.MkdirAll(filepath.Dir(absAudio), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(absAudio, []byte("ID3mockmp3bytes"), 0o644)
	_ = plStore.SetTrackState(pl.ID, "vid12345678", media.TrackReady, relAudio, "")

	resp, err = http.Get(ts.URL + "/api/media/yt/playlists/" + pl.ID + "/tracks/vid12345678/audio")
	if err != nil {
		t.Fatal(err)
	}
	audioBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(audioBytes) != "ID3mockmp3bytes" {
		t.Fatalf("unexpected track audio preview: status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), string(audioBytes))
	}

	// 13. Downloaded Audiobook Chapter List & Range Audio Streaming
	_, _ = absStore.QueueBooks([]media.ABSBookSummary{{ItemID: "ab-play-1", Title: "Dune", Author: "Frank Herbert", NumFiles: 2}})
	abFolderRel := "Audiobooks/Frank Herbert/Dune"
	abDir := filepath.Join(store.Get().Media.StagingDir, filepath.FromSlash(abFolderRel))
	if err := os.MkdirAll(abDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(abDir, "cover.jpg"), []byte("jpeg"), 0o644)
	_ = os.WriteFile(filepath.Join(abDir, ".hidden.m4a"), []byte("temp"), 0o644)
	_ = os.WriteFile(filepath.Join(abDir, "01 - Chapter 1.m4a"), []byte("0123456789chapter1"), 0o644)
	_ = os.WriteFile(filepath.Join(abDir, "02 - Chapter 2.m4a"), []byte("chapter2audio"), 0o644)
	_ = absStore.SetBookState("ab-play-1", media.ABSReady, abFolderRel, "", 2)

	resp, err = http.Get(ts.URL + "/api/media/abs/queue/ab-play-1/files")
	if err != nil {
		t.Fatal(err)
	}
	var abFilesResp struct {
		Files []absPlayableFile `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&abFilesResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(abFilesResp.Files) != 2 || abFilesResp.Files[0].Name != "01 - Chapter 1.m4a" {
		t.Fatalf("unexpected audiobook files list: status=%d files=%+v", resp.StatusCode, abFilesResp.Files)
	}

	// Range request on chapter 1
	rangeReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/media/abs/queue/ab-play-1/audio?file=01%20-%20Chapter%201.m4a", nil)
	rangeReq.Header.Set("Range", "bytes=0-3")
	resp, err = http.DefaultClient.Do(rangeReq)
	if err != nil {
		t.Fatal(err)
	}
	partBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || string(partBytes) != "0123" || resp.Header.Get("Content-Type") != "audio/mp4" {
		t.Fatalf("unexpected audiobook range audio: status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), string(partBytes))
	}

	// Reject path traversal
	resp, err = http.Get(ts.URL + "/api/media/abs/queue/ab-play-1/audio?file=../evil.m4a")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on path traversal, got %d", resp.StatusCode)
	}

	// 14. Move audiobook to custom Series folder + Reorganize endpoint
	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/media/abs/queue/ab-play-1", strings.NewReader(`{"series":"Dune Saga","series_seq":"1"}`))
	patchReq.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(patchReq)
	if err != nil {
		t.Fatal(err)
	}
	var patchedBook media.ABSQueuedBook
	if err := json.NewDecoder(resp.Body).Decode(&patchedBook); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || patchedBook.FolderRel != "Audiobooks/Dune Saga/01 - Dune" {
		t.Fatalf("unexpected PATCH audiobook series response: status=%d book=%+v", resp.StatusCode, patchedBook)
	}
	movedPath := filepath.Join(store.Get().Media.StagingDir, "Audiobooks", "Dune Saga", "01 - Dune", "01 - Chapter 1.m4a")
	if _, err := os.Stat(movedPath); err != nil {
		t.Fatalf("expected moved chapter on disk at %s: %v", movedPath, err)
	}

	resp, err = http.Post(ts.URL+"/api/media/abs/reorganize", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/media/abs/reorganize failed: status=%d", resp.StatusCode)
	}

	// 15. Streaming multipart upload directly to staging (no /tmp buffering)
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("category", "Music")
	_ = mw.WriteField("subfolder", "StreamTest")
	fw, err := mw.CreateFormFile("files", "song.mp3")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("streamed-mp3-data"))
	_ = mw.Close()

	resp, err = http.Post(ts.URL+"/api/media/upload", mw.FormDataContentType(), &mpBuf)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("streaming POST /api/media/upload failed: status=%d", resp.StatusCode)
	}
	streamedPath := filepath.Join(store.Get().Media.StagingDir, "Music", "StreamTest", "song.mp3")
	if raw, err := os.ReadFile(streamedPath); err != nil || string(raw) != "streamed-mp3-data" {
		t.Fatalf("expected streamed upload at %s, got %q err=%v", streamedPath, string(raw), err)
	}

	// 16. HEAD /api/viewer/export?mode=grid short-circuits without spawning ffmpeg
	mockRoot := filepath.Join(dir, "media")
	snapMgr := storage.NewSnapshotManager(dir, filepath.Join(dir, "snap"), "exfat")
	snapMgr.SetMockViewerRoot(mockRoot)
	eng.SetSnapshots(snapMgr)
	headEvDir := filepath.Join(mockRoot, "TeslaCam", "SentryClips", "2026-12-31_10-00-00")
	_ = os.MkdirAll(headEvDir, 0o755)
	_ = os.WriteFile(filepath.Join(headEvDir, "2026-12-31_10-00-00-front.mp4"), make([]byte, 128*1024), 0o644)
	headReq, _ := http.NewRequest(http.MethodHead, ts.URL+"/api/viewer/export?key=SentryClips/2026-12-31_10-00-00&mode=grid", nil)
	resp, err = http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /api/viewer/export?mode=grid expected 200, got %d", resp.StatusCode)
	}

	// 17. Tier 2 security hardening checks:
	// 17a. PUT /api/config cannot hijack server-owned paths/binaries or disable auth
	origCfg := store.Get()
	hijack := origCfg
	hijack.Media.FFmpegBinary = "/tmp/evil-ffmpeg"
	hijack.Media.YtDlpBinary = "/tmp/evil-ytdlp"
	hijack.Sync.RcloneBinary = "/tmp/evil-rclone"
	hijack.Device.DataDir = "/etc"
	hijack.Auth.Enabled = true
	hijack.Auth.PasswordHash = "forged"
	rawHijack, _ := json.Marshal(hijack)
	hReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/config", bytes.NewReader(rawHijack))
	hReq.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(hReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/config returned %d", resp.StatusCode)
	}
	afterHijack := store.Get()
	if afterHijack.Media.FFmpegBinary != origCfg.Media.FFmpegBinary ||
		afterHijack.Media.YtDlpBinary != origCfg.Media.YtDlpBinary ||
		afterHijack.Sync.RcloneBinary != origCfg.Sync.RcloneBinary ||
		afterHijack.Device.DataDir != origCfg.Device.DataDir ||
		afterHijack.Auth.Enabled != origCfg.Auth.Enabled {
		t.Fatalf("PUT /api/config allowed modifying locked server-owned fields: %+v", afterHijack)
	}

	// 17b. CSRF check blocks cross-origin POST and cross-site Sec-Fetch-Site
	csrfReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sync/now", nil)
	csrfReq.Header.Set("Origin", "http://evil.example.com")
	resp, err = http.DefaultClient.Do(csrfReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin POST, got %d", resp.StatusCode)
	}
	csrfReq2, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/sync/now", nil)
	csrfReq2.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err = http.DefaultClient.Do(csrfReq2)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-site Sec-Fetch-Site POST, got %d", resp.StatusCode)
	}

	// 17c. ABS cover rejects path traversal id
	resp, err = http.Get(ts.URL + "/api/media/abs/cover?id=../secret")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on invalid cover id, got %d", resp.StatusCode)
	}

	// 17d. Cache-Control & nosniff headers on diagnostics and viewer thumbs
	resp, err = http.Get(ts.URL + "/api/diagnostics")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on /api/diagnostics, got %q", resp.Header.Get("Cache-Control"))
	}
	resp, err = http.Get(ts.URL + "/api/viewer/thumb?key=SentryClips/2026-12-30_10-00-00")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "private, max-age=3600" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected thumb headers: cc=%q xcto=%q", resp.Header.Get("Cache-Control"), resp.Header.Get("X-Content-Type-Options"))
	}

	// 17e. Auth login lockout after 5 failures + SameSite=Strict cookie
	resp, err = authedClient.Post(ts.URL+"/api/auth/password", "application/json", strings.NewReader(`{"enabled":true,"new_password":"lockout-test-pin"}`))
	if err != nil {
		t.Fatal(err)
	}
	setCookie := resp.Header.Get("Set-Cookie")
	resp.Body.Close()
	if !strings.Contains(strings.ToLower(setCookie), "samesite=strict") {
		t.Fatalf("expected SameSite=Strict session cookie, got %q", setCookie)
	}
	for i := 0; i < 5; i++ {
		rFail, err := http.Post(ts.URL+"/api/auth/login", "application/json", strings.NewReader(`{"password":"wrong-pin"}`))
		if err != nil {
			t.Fatal(err)
		}
		rFail.Body.Close()
		if rFail.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: expected 401, got %d", i+1, rFail.StatusCode)
		}
	}
	rLock, err := http.Post(ts.URL+"/api/auth/login", "application/json", strings.NewReader(`{"password":"lockout-test-pin"}`))
	if err != nil {
		t.Fatal(err)
	}
	rLock.Body.Close()
	if rLock.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 lockout after 5 failures, got %d", rLock.StatusCode)
	}
}

func TestViewerPinDeleteAndMQTTTestEndpoint(t *testing.T) {
	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true
	defaults.Storage.MockMediaDir = filepath.Join(dir, "mock_teslacam")

	evKey := "SentryClips/2026-12-30_16-00-00"
	evDir := filepath.Join(defaults.Storage.MockMediaDir, "TeslaCam", "SentryClips", "2026-12-30_16-00-00")
	if err := os.MkdirAll(evDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(evDir, "2026-12-30_16-00-00-front.mp4"), make([]byte, 128*1024), 0o644)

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
		storage.NewMockMounter(defaults.Storage.MockMediaDir),
		wifi.NewMockMonitor("HomeWiFi"),
		uploader.NewMockUploader(filepath.Join(dir, "backups")),
		notify.NewDispatcher(nil),
		logger,
	)
	sm := storage.NewSnapshotManager(dir, "", "vfat")
	sm.SetMockViewerRoot(defaults.Storage.MockMediaDir)
	eng.SetSnapshots(sm)

	srv := NewServer(store, ledger, eng, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Pin clip and verify GET /api/viewer/events reflects pinned=true
	resp, err := http.Post(ts.URL+"/api/viewer/pin", "application/json", strings.NewReader(`{"key":"`+evKey+`","pinned":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/viewer/pin returned %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/viewer/events")
	if err != nil {
		t.Fatal(err)
	}
	var evResp struct {
		Available bool             `json:"available"`
		ReadOnly  bool             `json:"read_only"`
		Events    []viewerEventDTO `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&evResp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !evResp.Available || len(evResp.Events) != 1 || !evResp.Events[0].Pinned {
		t.Fatalf("expected 1 pinned viewer event, got %+v", evResp)
	}

	// 2. Reject invalid / traversal keys
	badReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/viewer/event?key=SentryClips/../escape", nil)
	resp, err = http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for traversal delete key, got %d", resp.StatusCode)
	}

	// 3. Read-only viewer mode (-teslacam) blocks delete strictly
	srv.SetReadOnlyViewer(true)
	roReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/viewer/event?key="+evKey, nil)
	resp, err = http.DefaultClient.Do(roReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when read-only viewer blocks delete, got %d", resp.StatusCode)
	}
	if _, err := os.Stat(evDir); err != nil {
		t.Fatalf("read-only viewer must never delete clip on disk: %v", err)
	}

	// 4. Disable read-only -> mock mode deletes clip immediately
	srv.SetReadOnlyViewer(false)
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/viewer/event?key="+evKey, nil)
	resp, err = http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 immediate delete in mock mode, got %d", resp.StatusCode)
	}
	if _, err := os.Stat(evDir); !os.IsNotExist(err) {
		t.Fatalf("expected clip folder removed from mock TeslaCam dir")
	}

	// 5. POST /api/mqtt/test against tiny local TCP CONNACK stub
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 512)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte{0x20, 0x02, 0x00, 0x00}) // MQTT CONNACK accepted
	}()

	resp, err = http.Post(ts.URL+"/api/mqtt/test", "application/json", strings.NewReader(`{"broker_url":"tcp://`+ln.Addr().String()+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/mqtt/test expected 200, got %d", resp.StatusCode)
	}
}

func TestConfigBackupRestoreStitchAndStorageBreakdown(t *testing.T) {
	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true
	defaults.Storage.MockMediaDir = filepath.Join(dir, "mock_teslacam")
	defaults.Media.MockMediaDir = filepath.Join(dir, "mock_music")

	// Seed 2 Sentry clips (1 uploaded & unpinned, 1 uploaded & pinned) + 1 Saved clip (un-uploaded) + 2 segments
	evUploaded := filepath.Join(defaults.Storage.MockMediaDir, "TeslaCam", "SentryClips", "2026-12-30_10-00-00")
	evPinned := filepath.Join(defaults.Storage.MockMediaDir, "TeslaCam", "SentryClips", "2026-12-30_11-00-00")
	evMulti := filepath.Join(defaults.Storage.MockMediaDir, "TeslaCam", "SavedClips", "2026-12-30_12-00-00")
	for _, p := range []string{evUploaded, evPinned, evMulti} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(evUploaded, "2026-12-30_10-00-00-front.mp4"), make([]byte, 128*1024), 0o644)
	_ = os.WriteFile(filepath.Join(evPinned, "2026-12-30_11-00-00-front.mp4"), make([]byte, 128*1024), 0o644)
	_ = os.WriteFile(filepath.Join(evMulti, "2026-12-30_12-00-00-front.mp4"), make([]byte, 128*1024), 0o644)
	_ = os.WriteFile(filepath.Join(evMulti, "2026-12-30_12-01-00-front.mp4"), make([]byte, 128*1024), 0o644)

	// Seed staged music & audiobook files
	_ = os.MkdirAll(filepath.Join(defaults.Media.StagingDir, "Music"), 0o755)
	_ = os.WriteFile(filepath.Join(defaults.Media.StagingDir, "Music", "track.mp3"), make([]byte, 4096), 0o644)

	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}
	cfg := store.Get()
	cfg.Device.Name = "MyModelY"
	cfg.MQTT = config.MQTTConfig{Enabled: true, BrokerURL: "tcp://192.168.0.50:1883", Password: "mqtt-secret-val"}
	_ = store.Update(cfg)

	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = ledger.MarkUploaded("SentryClips/2026-12-30_10-00-00", state.UploadReceipt{DestinationID: "nas-1", Bytes: 128 * 1024})
	_ = ledger.MarkUploaded("SentryClips/2026-12-30_11-00-00", state.UploadReceipt{DestinationID: "nas-1", Bytes: 128 * 1024})
	_ = ledger.SetPinned("SentryClips/2026-12-30_11-00-00", true)

	logger := logging.NewRingLogger(50, io.Discard)
	eng := syncer.NewEngine(
		store,
		ledger,
		gadget.NewMockController("mock"),
		storage.NewMockMounter(defaults.Storage.MockMediaDir),
		wifi.NewMockMonitor("HomeWiFi"),
		uploader.NewMockUploader(filepath.Join(dir, "backups")),
		notify.NewDispatcher(nil),
		logger,
	)
	sm := storage.NewSnapshotManager(dir, "", "vfat")
	sm.SetMockViewerRoot(defaults.Storage.MockMediaDir)
	eng.SetSnapshots(sm)

	ytStore, _ := media.NewYTPlaylistStore(filepath.Join(dir, "yt.json"))
	pl, _ := ytStore.CreatePlaylist("RoadTrip", "mp3", "192K", "")
	_, _ = ytStore.AddTracks(pl.ID, []media.SearchResult{{VideoID: "abc12345678", Title: "Song A", Artist: "Artist A"}})
	absStore, _ := media.NewABSStore(filepath.Join(dir, "abs.json"))
	_ = absStore.SaveConnection(media.ABSConnection{ServerURL: "http://abs.local:13378", APIKey: "abs-secret-token"})

	srv := NewServer(store, ledger, eng, logger)
	srv.SetYTGrabber(media.NewYTAutoGrabber(store, ytStore, logger))
	srv.SetABSGrabber(media.NewABSAutoGrabber(store, absStore, nil, logger))
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Export backup bundle with secrets (and verify Auth hash never exported)
	resp, err := http.Get(ts.URL + "/api/config/export?include_secrets=1")
	if err != nil {
		t.Fatal(err)
	}
	backupRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(backupRaw), "mqtt-secret-val") || !strings.Contains(string(backupRaw), "abs-secret-token") {
		t.Fatalf("unexpected export backup: status=%d", resp.StatusCode)
	}

	// Mutate config on target, tamper server-owned binary inside backup JSON, then import
	mut := store.Get()
	mut.Device.Name = "ResetName"
	mut.MQTT.Password = "other"
	_ = store.Update(mut)

	var tampered map[string]any
	_ = json.Unmarshal(backupRaw, &tampered)
	cfgMap := tampered["config"].(map[string]any)
	mediaMap := cfgMap["media"].(map[string]any)
	mediaMap["ffmpeg_binary"] = "/tmp/evil-ffmpeg"
	tamperedBytes, _ := json.Marshal(tampered)

	resp, err = http.Post(ts.URL+"/api/config/import", "application/json", bytes.NewReader(tamperedBytes))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/config/import failed: status=%d", resp.StatusCode)
	}
	restored := store.Get()
	if restored.Device.Name != "MyModelY" || restored.MQTT.Password != "mqtt-secret-val" {
		t.Fatalf("expected restored Device.Name & MQTT password, got %q / %q", restored.Device.Name, restored.MQTT.Password)
	}
	if restored.Media.FFmpegBinary == "/tmp/evil-ffmpeg" {
		t.Fatalf("POST /api/config/import must lock server-owned binary paths")
	}

	// 2. Stitch export HEAD short-circuit & invalid angle rejection
	headReq, _ := http.NewRequest(http.MethodHead, ts.URL+"/api/viewer/export?key=SavedClips/2026-12-30_12-00-00&mode=stitch&angle=front", nil)
	resp, err = http.DefaultClient.Do(headReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD stitch export expected 200, got %d", resp.StatusCode)
	}
	resp, err = http.Get(ts.URL + "/api/viewer/export?key=SavedClips/2026-12-30_12-00-00&mode=stitch&angle=evil")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid stitch angle expected 400, got %d", resp.StatusCode)
	}

	// 3. Storage breakdown & one-tap prune
	resp, err = http.Get(ts.URL + "/api/storage/breakdown")
	if err != nil {
		t.Fatal(err)
	}
	var sb struct {
		CamAvailable     bool  `json:"cam_available"`
		ReclaimableClips int   `json:"reclaimable_clips"`
		MediaTotalBytes  int64 `json:"media_total_bytes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&sb); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !sb.CamAvailable || sb.ReclaimableClips != 1 || sb.MediaTotalBytes != 4096 {
		t.Fatalf("unexpected storage breakdown: %+v", sb)
	}

	// Read-only viewer blocks prune
	srv.SetReadOnlyViewer(true)
	resp, err = http.Post(ts.URL+"/api/storage/prune", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on read-only prune, got %d", resp.StatusCode)
	}
	srv.SetReadOnlyViewer(false)

	// One-tap prune removes uploaded unpinned clip while preserving pinned & un-uploaded clips
	resp, err = http.Post(ts.URL+"/api/storage/prune", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	var pr struct {
		EventsPruned int `json:"events_pruned"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || pr.EventsPruned != 1 {
		t.Fatalf("expected 1 pruned event, got status=%d res=%+v", resp.StatusCode, pr)
	}
	if _, err := os.Stat(evUploaded); !os.IsNotExist(err) {
		t.Fatalf("expected uploaded unpinned clip pruned")
	}
	if _, err := os.Stat(evPinned); err != nil {
		t.Fatalf("expected pinned clip preserved")
	}
	if _, err := os.Stat(evMulti); err != nil {
		t.Fatalf("expected un-uploaded saved clip preserved")
	}

	// 4. Clip note endpoint & GET /api/doctor pre-flight endpoint
	resp, err = http.Post(ts.URL+"/api/viewer/note", "application/json", strings.NewReader(`{"key":"SavedClips/2026-12-30_12-00-00","note":"Near miss on highway"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/viewer/note returned %d", resp.StatusCode)
	}
	resp, err = http.Get(ts.URL + "/api/viewer/events")
	if err != nil {
		t.Fatal(err)
	}
	var noteCheck struct {
		Events []viewerEventDTO `json:"events"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&noteCheck)
	resp.Body.Close()
	foundNote := false
	for _, ev := range noteCheck.Events {
		if ev.Key == "SavedClips/2026-12-30_12-00-00" && ev.Note == "Near miss on highway" {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("expected saved clip note reflected in /api/viewer/events: %+v", noteCheck.Events)
	}

	resp, err = http.Get(ts.URL + "/api/doctor")
	if err != nil {
		t.Fatal(err)
	}
	var docRep struct {
		Healthy   bool `json:"healthy"`
		PassCount int  `json:"pass_count"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&docRep)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !docRep.Healthy || docRep.PassCount < 4 {
		t.Fatalf("unexpected /api/doctor response: status=%d rep=%+v", resp.StatusCode, docRep)
	}
}
