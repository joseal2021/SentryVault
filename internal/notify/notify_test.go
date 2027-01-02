package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/storage"
)

func TestDispatchers(t *testing.T) {
	thumbPath := filepath.Join(t.TempDir(), "thumb.png")
	if err := os.WriteFile(thumbPath, []byte("fakepng"), 0o644); err != nil {
		t.Fatal(err)
	}

	ev := storage.ClipEvent{
		Key:        "SentryClips/2026-12-27_14-30-00",
		FolderType: "SentryClips",
		EventTime:  time.Date(2026, 12, 27, 14, 30, 0, 0, time.UTC),
		City:       "San Jose",
		Reason:     "sentry_aware_object_detection",
		Camera:     "0",
		ClipCount:  4,
		TotalBytes: 80 * 1024 * 1024,
		ThumbPath:  thumbPath,
	}
	payload := BuildClipPayload("SentryVault", "http://sentryvault.local", ev, []string{"Home NAS"})
	dispatcher := NewDispatcher(nil)

	t.Run("Discord Multipart With Thumb", func(t *testing.T) {
		var gotCT string
		var gotBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotCT = r.Header.Get("Content-Type")
			raw, _ := io.ReadAll(r.Body)
			gotBody = string(raw)
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		ch := config.NotificationChannel{
			ID: "d1", Name: "Discord", Type: config.NotifyDiscord,
			Enabled: true, OnSentryEvent: true, WebhookURL: srv.URL,
		}
		if errs := dispatcher.NotifyAll(context.Background(), []config.NotificationChannel{ch}, payload); len(errs) != 0 {
			t.Fatalf("discord notify failed: %v", errs)
		}
		if !strings.HasPrefix(gotCT, "multipart/form-data") || !strings.Contains(gotBody, "Sentry Event Backed Up") || !strings.Contains(gotBody, "http://sentryvault.local/?clip=") {
			t.Fatalf("unexpected discord request: ct=%s body=%s", gotCT, gotBody)
		}
	})

	t.Run("ntfy With Auth And Thumb", func(t *testing.T) {
		var gotTitle, gotAuth, gotFilename, gotClick string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotTitle = r.Header.Get("Title")
			gotAuth = r.Header.Get("Authorization")
			gotFilename = r.Header.Get("Filename")
			gotClick = r.Header.Get("Click")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ch := config.NotificationChannel{
			ID: "n1", Name: "ntfy", Type: config.NotifyNtfy,
			Enabled: true, OnSentryEvent: true, TopicURL: srv.URL, AuthToken: "tok123",
		}
		if errs := dispatcher.NotifyAll(context.Background(), []config.NotificationChannel{ch}, payload); len(errs) != 0 {
			t.Fatalf("ntfy notify failed: %v", errs)
		}
		if gotTitle != "Tesla Sentry Event Backed Up" || gotAuth != "Bearer tok123" || gotFilename != "thumb.png" || !strings.Contains(gotClick, "/?clip=SentryClips") {
			t.Fatalf("unexpected ntfy headers: title=%q auth=%q file=%q click=%q", gotTitle, gotAuth, gotFilename, gotClick)
		}
	})

	t.Run("Generic Webhook", func(t *testing.T) {
		var received Payload
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&received)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		ch := config.NotificationChannel{
			ID: "w1", Name: "HA Webhook", Type: config.NotifyWebhook,
			Enabled: true, OnSentryEvent: true, WebhookURL: srv.URL,
		}
		if errs := dispatcher.NotifyAll(context.Background(), []config.NotificationChannel{ch}, payload); len(errs) != 0 {
			t.Fatalf("webhook notify failed: %v", errs)
		}
		if received.Kind != KindSentryEvent || received.DeviceName != "SentryVault" {
			t.Fatalf("unexpected webhook payload: %+v", received)
		}
	})

	t.Run("ntfy RFC2047 UTF-8 And Newline Header Sanitization", func(t *testing.T) {
		if got := encodeNtfyHeader("Plain ASCII Title"); got != "Plain ASCII Title" {
			t.Fatalf("expected plain ASCII unchanged, got %q", got)
		}
		if got := encodeNtfyHeader("Line1\r\nLine2"); got != "Line1 Line2" {
			t.Fatalf("expected newlines stripped, got %q", got)
		}
		gotUTF8 := encodeNtfyHeader("🚨 Sentry Event • München")
		if !strings.HasPrefix(gotUTF8, "=?utf-8?q?") {
			t.Fatalf("expected RFC 2047 Q-encoding for non-ASCII ntfy header, got %q", gotUTF8)
		}
	})
}
