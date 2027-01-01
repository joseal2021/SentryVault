package media

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
)

func TestABSAutoGrabberBrowseLoginAndDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user": map[string]string{"token": "tok-abc"},
			})
		case "/api/libraries":
			if r.Header.Get("Authorization") != "Bearer tok-abc" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"libraries": []map[string]string{{"id": "lib-1", "name": "Audiobooks", "mediaType": "book"}},
			})
		case "/api/me/items-in-progress":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"libraryItems": []map[string]any{
					{
						"id": "book-1",
						"media": map[string]any{
							"metadata":      map[string]string{"title": "Dune", "authorName": "Frank Herbert"},
							"duration":      72000,
							"numAudioFiles": 2,
						},
						"userMediaProgress": map[string]any{"progress": 0.35, "isFinished": false},
					},
				},
			})
		case "/api/items/book-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "book-1",
				"media": map[string]any{
					"coverPath": "/covers/dune.jpg",
					"metadata": map[string]any{
						"title":      "Dune",
						"authorName": "Frank Herbert",
						"seriesName": "Dune Chronicles #1",
					},
					"audioFiles": []map[string]any{
						{"ino": "f1", "metadata": map[string]any{"filename": "Chapter1.m4b", "size": 5}},
						{"ino": "f2", "metadata": map[string]any{"filename": "Chapter2.m4b", "size": 5}},
					},
				},
			})
		case "/api/items/book-1/cover":
			img := image.NewRGBA(image.Rect(0, 0, 16, 16))
			for y := 0; y < 16; y++ {
				for x := 0; x < 16; x++ {
					img.Set(x, y, color.RGBA{82, 102, 235, 255})
				}
			}
			var buf bytes.Buffer
			_ = png.Encode(&buf, img)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(buf.Bytes())
		case "/api/items/book-1/file/f1", "/api/items/book-1/file/f2":
			_, _ = io.WriteString(w, "audio")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfgStore, err := config.NewStore(filepath.Join(dir, "config.json"), config.DefaultConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	absStore, err := NewABSStore(filepath.Join(dir, "abs.json"))
	if err != nil {
		t.Fatal(err)
	}

	grabber := NewABSAutoGrabber(cfgStore, absStore, srv.Client(), logging.NewRingLogger(50, io.Discard))

	// 1. Login with username/password -> retrieves API token
	token, err := grabber.Login(context.Background(), srv.URL, "alan", "pw")
	if err != nil || token != "tok-abc" {
		t.Fatalf("ABS login failed: token=%q err=%v", token, err)
	}

	err = absStore.SaveConnection(ABSConnection{
		ServerURL:      srv.URL,
		APIKey:         token,
		LibraryID:      "lib-1",
		AutoGrabInProg: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. Browse libraries
	libs, err := grabber.BrowseLibraries(context.Background())
	if err != nil || len(libs) != 1 || libs[0].ID != "lib-1" {
		t.Fatalf("BrowseLibraries failed: %+v err=%v", libs, err)
	}

	// 3. Auto-grab "In Progress" books and start background worker
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	grabber.Start(ctx)

	added, err := grabber.CheckAutoGrabRules(ctx)
	if err != nil || added != 1 {
		t.Fatalf("expected 1 in-progress book queued, got %d err=%v", added, err)
	}

	// Wait for both chapters to download into StagingDir/Audiobooks/Dune Chronicles/01 - Dune/
	deadline := time.Now().Add(12 * time.Second)
	var ready bool
	for time.Now().Before(deadline) {
		for _, b := range absStore.ListBooks() {
			if b.ItemID == "book-1" && b.Status == ABSReady {
				ready = true
			}
		}
		if ready {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("expected audiobook downloaded to ABSReady, got %+v", absStore.ListBooks())
	}

	ch1 := filepath.Join(cfgStore.Get().Media.StagingDir, "Audiobooks", "Dune Chronicles", "01 - Dune", "01 - Chapter1.m4a")
	ch2 := filepath.Join(cfgStore.Get().Media.StagingDir, "Audiobooks", "Dune Chronicles", "01 - Dune", "02 - Chapter2.m4a")
	cov := filepath.Join(cfgStore.Get().Media.StagingDir, "Audiobooks", "Dune Chronicles", "01 - Dune", "cover.jpg")
	if _, err := os.Stat(ch1); err != nil {
		t.Fatalf("missing zero-padded chapter 1 at %s: %v", ch1, err)
	}
	if _, err := os.Stat(ch2); err != nil {
		t.Fatalf("missing zero-padded chapter 2 at %s: %v", ch2, err)
	}
	if _, err := os.Stat(cov); err != nil {
		t.Fatalf("missing audiobook cover.jpg at %s: %v", cov, err)
	}

	// Verify live folder move via UpdateBookFolder
	movedBook, err := grabber.UpdateBookFolder("book-1", "Sci-Fi Classics", "3")
	if err != nil {
		t.Fatalf("UpdateBookFolder failed: %v", err)
	}
	if movedBook.FolderRel != "Audiobooks/Sci-Fi Classics/03 - Dune" {
		t.Fatalf("unexpected moved FolderRel: %q", movedBook.FolderRel)
	}
	movedCh1 := filepath.Join(cfgStore.Get().Media.StagingDir, "Audiobooks", "Sci-Fi Classics", "03 - Dune", "01 - Chapter1.m4a")
	if _, err := os.Stat(movedCh1); err != nil {
		t.Fatalf("expected moved chapter at %s: %v", movedCh1, err)
	}
	if _, err := os.Stat(filepath.Join(cfgStore.Get().Media.StagingDir, "Audiobooks", "Dune Chronicles")); !os.IsNotExist(err) {
		t.Fatalf("expected empty old series dir pruned")
	}

	absStore.MarkAllReadyAsSynced()
	if absStore.ListBooks()[0].Status != ABSSynced {
		t.Fatalf("expected ABSSynced after flush")
	}
}
