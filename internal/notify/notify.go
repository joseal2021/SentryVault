package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/storage"
)

type EventKind string

const (
	KindSentryEvent EventKind = "sentry_event"
	KindSavedEvent  EventKind = "saved_event"
	KindSyncSummary EventKind = "sync_summary"
	KindError       EventKind = "error"
	KindLowStorage  EventKind = "low_storage"
	KindTest        EventKind = "test"
)

type Payload struct {
	Kind       EventKind         `json:"kind"`
	DeviceName string            `json:"device_name"`
	Title      string            `json:"title"`
	Message    string            `json:"message"`
	ActionURL  string            `json:"action_url,omitempty"`
	Timestamp  time.Time         `json:"timestamp"`
	ThumbPath  string            `json:"-"`
	Fields     map[string]string `json:"fields,omitempty"`
}

type Dispatcher struct {
	client *http.Client
}

func NewDispatcher(client *http.Client) *Dispatcher {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &Dispatcher{client: client}
}

func BuildClipPayload(deviceName, dashboardURL string, ev storage.ClipEvent, destNames []string) Payload {
	kind := KindSavedEvent
	title := "Tesla Saved Clip Backed Up"
	if ev.FolderType == "SentryClips" {
		kind = KindSentryEvent
		title = "Tesla Sentry Event Backed Up"
	}

	location := strings.Trim(strings.Join([]string{ev.Street, ev.City}, ", "), ", ")
	if location == "" && ev.EstLat != "" && ev.EstLon != "" {
		location = ev.EstLat + ", " + ev.EstLon
	}
	if location == "" {
		location = "Unknown location"
	}

	reason := storage.ReasonLabel(ev.Reason)
	camera := storage.CameraLabel(ev.Camera)
	sizeMB := float64(ev.TotalBytes) / (1024 * 1024)

	msg := fmt.Sprintf("%s • %s • %s (%d clips, %.1f MB) → %s",
		reason, camera, location, ev.ClipCount, sizeMB, strings.Join(destNames, ", "))

	var actionURL string
	base := strings.TrimRight(strings.TrimSpace(dashboardURL), "/")
	if base != "" && ev.Key != "" {
		actionURL = base + "/?clip=" + url.QueryEscape(ev.Key)
	}

	fields := map[string]string{
		"Event":        ev.Key,
		"Reason":       reason,
		"Camera":       camera,
		"Location":     location,
		"Clips":        fmt.Sprintf("%d (%.1f MB)", ev.ClipCount, sizeMB),
		"Destinations": strings.Join(destNames, ", "),
	}
	if actionURL != "" {
		fields["Open Clip"] = actionURL
	}

	return Payload{
		Kind:       kind,
		DeviceName: deviceName,
		Title:      title,
		Message:    msg,
		ActionURL:  actionURL,
		Timestamp:  ev.EventTime,
		ThumbPath:  ev.ThumbPath,
		Fields:     fields,
	}
}

func (d *Dispatcher) NotifyAll(ctx context.Context, channels []config.NotificationChannel, p Payload) []error {
	if p.Timestamp.IsZero() {
		p.Timestamp = time.Now().UTC()
	}
	var errs []error
	for _, ch := range channels {
		if !ch.Enabled && p.Kind != KindTest {
			continue
		}
		if !shouldSend(ch, p.Kind) {
			continue
		}
		if err := d.SendChannel(ctx, ch, p); err != nil {
			errs = append(errs, fmt.Errorf("%s (%s): %w", ch.Name, ch.Type, err))
		}
	}
	return errs
}

func shouldSend(ch config.NotificationChannel, kind EventKind) bool {
	switch kind {
	case KindTest:
		return true
	case KindSentryEvent:
		return ch.OnSentryEvent
	case KindSavedEvent:
		return ch.OnSavedEvent
	case KindSyncSummary:
		return ch.OnSyncSummary
	case KindError:
		return ch.OnError
	case KindLowStorage:
		return ch.OnLowStorage
	default:
		return false
	}
}

func (d *Dispatcher) SendChannel(ctx context.Context, ch config.NotificationChannel, p Payload) error {
	switch ch.Type {
	case config.NotifyDiscord:
		return d.sendDiscord(ctx, ch, p)
	case config.NotifyTelegram:
		return d.sendTelegram(ctx, ch, p)
	case config.NotifyNtfy:
		return d.sendNtfy(ctx, ch, p)
	case config.NotifyWebhook:
		return d.sendWebhook(ctx, ch, p)
	default:
		return fmt.Errorf("unsupported notification type %q", ch.Type)
	}
}

func (d *Dispatcher) sendDiscord(ctx context.Context, ch config.NotificationChannel, p Payload) error {
	color := 0x3B82F6 // blue
	switch p.Kind {
	case KindSentryEvent:
		color = 0xEF4444 // red
	case KindError:
		color = 0xDC2626
	case KindLowStorage:
		color = 0xF59E0B // amber
	case KindSyncSummary, KindTest:
		color = 0x10B981 // emerald
	}

	type discordField struct {
		Name   string `json:"name"`
		Value  string `json:"value"`
		Inline bool   `json:"inline"`
	}
	var fields []discordField
	for k, v := range p.Fields {
		fields = append(fields, discordField{Name: k, Value: v, Inline: true})
	}

	embed := map[string]any{
		"title":       p.Title,
		"description": p.Message,
		"color":       color,
		"timestamp":   p.Timestamp.Format(time.RFC3339),
		"footer":      map[string]string{"text": p.DeviceName},
		"fields":      fields,
	}
	if p.ActionURL != "" {
		embed["url"] = p.ActionURL
	}

	hasThumb := fileExists(p.ThumbPath)
	if hasThumb {
		embed["image"] = map[string]string{"url": "attachment://thumb.png"}
	}

	payloadJSON, err := json.Marshal(map[string]any{
		"username": p.DeviceName,
		"embeds":   []any{embed},
	})
	if err != nil {
		return err
	}

	if !hasThumb {
		return d.postJSON(ctx, ch.WebhookURL, payloadJSON, nil)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("payload_json", string(payloadJSON)); err != nil {
		return err
	}
	if err := attachFile(mw, "files[0]", "thumb.png", p.ThumbPath); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ch.WebhookURL, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return d.doRequest(req)
}

func (d *Dispatcher) sendTelegram(ctx context.Context, ch config.NotificationChannel, p Payload) error {
	base := fmt.Sprintf("https://api.telegram.org/bot%s", ch.BotToken)
	// Allow custom endpoint override in WebhookURL for testing/self-hosted bot API
	if strings.TrimSpace(ch.WebhookURL) != "" {
		base = strings.TrimRight(ch.WebhookURL, "/")
	}

	text := fmt.Sprintf("*%s*\n%s", escapeTelegramMarkdown(p.Title), escapeTelegramMarkdown(p.Message))
	caption := p.Title + "\n" + p.Message
	if p.ActionURL != "" {
		text += "\n" + p.ActionURL
		caption += "\n" + p.ActionURL
	}
	if fileExists(p.ThumbPath) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("chat_id", ch.ChatID)
		_ = mw.WriteField("caption", caption)
		if err := attachFile(mw, "photo", "thumb.png", p.ThumbPath); err != nil {
			return err
		}
		if err := mw.Close(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/sendPhoto", &body)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return d.doRequest(req)
	}

	payload, _ := json.Marshal(map[string]any{
		"chat_id":    ch.ChatID,
		"text":       text,
		"parse_mode": "Markdown",
	})
	return d.postJSON(ctx, base+"/sendMessage", payload, nil)
}

// encodeNtfyHeader sanitizes CR/LF and RFC 2047 Q-encodes non-ASCII text
// so ntfy HTTP headers (Title, Message) handle UTF-8, accented letters, and emojis safely.
func encodeNtfyHeader(val string) string {
	clean := strings.TrimSpace(strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(val))
	if clean == "" {
		return ""
	}
	nonASCII := false
	for i := 0; i < len(clean); i++ {
		if clean[i] >= 0x80 || clean[i] < 0x20 {
			nonASCII = true
			break
		}
	}
	if !nonASCII {
		return clean
	}
	return mime.QEncoding.Encode("utf-8", clean)
}

func (d *Dispatcher) sendNtfy(ctx context.Context, ch config.NotificationChannel, p Payload) error {
	var bodyReader io.Reader = strings.NewReader(p.Message)
	method := http.MethodPost
	attachThumb := fileExists(p.ThumbPath)
	if attachThumb {
		raw, err := os.ReadFile(p.ThumbPath)
		if err == nil {
			bodyReader = bytes.NewReader(raw)
			method = http.MethodPut
		} else {
			attachThumb = false
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, ch.TopicURL, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Title", encodeNtfyHeader(p.Title))
	if p.ActionURL != "" {
		req.Header.Set("Click", encodeNtfyHeader(p.ActionURL))
	}
	if attachThumb {
		req.Header.Set("Filename", "thumb.png")
		req.Header.Set("Message", encodeNtfyHeader(p.Message))
	}
	switch p.Kind {
	case KindSentryEvent:
		req.Header.Set("Priority", "high")
		req.Header.Set("Tags", "rotating_light,car")
	case KindError:
		req.Header.Set("Priority", "high")
		req.Header.Set("Tags", "warning")
	default:
		req.Header.Set("Tags", "car,floppy_disk")
	}
	if strings.TrimSpace(ch.AuthToken) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(ch.AuthToken))
	}
	return d.doRequest(req)
}

func (d *Dispatcher) sendWebhook(ctx context.Context, ch config.NotificationChannel, p Payload) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	headers := make(map[string]string, len(ch.Headers)+1)
	for k, v := range ch.Headers {
		headers[k] = v
	}
	if strings.TrimSpace(ch.AuthToken) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(ch.AuthToken)
	}
	return d.postJSON(ctx, ch.WebhookURL, raw, headers)
}

func (d *Dispatcher) postJSON(ctx context.Context, url string, payload []byte, headers map[string]string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return d.doRequest(req)
}

func (d *Dispatcher) doRequest(req *http.Request) error {
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func attachFile(mw *multipart.Writer, fieldName, fileName, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	part, err := mw.CreateFormFile(fieldName, filepath.Base(fileName))
	if err != nil {
		return err
	}
	_, err = io.Copy(part, f)
	return err
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func escapeTelegramMarkdown(s string) string {
	replacer := strings.NewReplacer("_", "\\_", "*", "\\*", "`", "\\`", "[", "\\[")
	return replacer.Replace(s)
}
