package media

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"sentryvault/internal/config"
)

type rssDocument struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

type rssItem struct {
	Title     string `xml:"title"`
	PubDate   string `xml:"pubDate"`
	Enclosure struct {
		URL  string `xml:"url,attr"`
		Type string `xml:"type,attr"`
	} `xml:"enclosure"`
}

func (s *Syncer) syncPodcastRSS(ctx context.Context, src config.MediaSource, mediaRoot string) (SyncResult, error) {
	if src.PodcastRSS == nil || strings.TrimSpace(src.PodcastRSS.FeedURL) == "" {
		return SyncResult{}, errors.New("podcast feed_url is required")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.PodcastRSS.FeedURL, nil)
	if err != nil {
		return SyncResult{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return SyncResult{}, fmt.Errorf("fetch podcast feed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return SyncResult{}, fmt.Errorf("podcast feed HTTP %d", resp.StatusCode)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return SyncResult{}, err
	}

	var doc rssDocument
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return SyncResult{}, fmt.Errorf("parse podcast RSS XML: %w", err)
	}

	showName := sanitizeSegment(doc.Channel.Title)
	if showName == "" {
		showName = sanitizeSegment(src.Name)
	}
	if showName == "" {
		showName = "Podcast"
	}

	showDir := filepath.Join(targetSubdir(mediaRoot, src.TargetFolder, "Podcasts"), showName)
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		return SyncResult{}, err
	}

	maxEp := src.PodcastRSS.MaxEpisodes
	if maxEp <= 0 {
		maxEp = 5
	}

	var res SyncResult
	keepFiles := make(map[string]bool)
	kept := 0

	for _, item := range doc.Channel.Items {
		if kept >= maxEp {
			break
		}
		encURL := strings.TrimSpace(item.Enclosure.URL)
		if encURL == "" {
			continue
		}

		ext := guessAudioExt(encURL, item.Enclosure.Type)
		datePrefix := parseRSSDatePrefix(item.PubDate)
		epTitle := sanitizeSegment(item.Title)
		if epTitle == "" {
			epTitle = fmt.Sprintf("Episode_%d", kept+1)
		}
		fileName := fmt.Sprintf("%s - %s%s", datePrefix, epTitle, ext)
		keepFiles[fileName] = true
		kept++

		dstPath := filepath.Join(showDir, fileName)
		if info, err := os.Stat(dstPath); err == nil && info.Size() > 0 {
			continue
		}

		dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, encURL, nil)
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}
		n, err := s.downloadToFile(ctx, dlReq, dstPath)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("episode %q: %v", item.Title, err))
			continue
		}
		res.FilesAdded++
		res.BytesAdded += n
	}

	// Prune older episodes beyond MaxEpisodes
	entries, err := os.ReadDir(showDir)
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if !keepFiles[e.Name()] {
				if os.Remove(filepath.Join(showDir, e.Name())) == nil {
					res.FilesRemoved++
				}
			}
		}
	}

	return res, nil
}

func parseRSSDatePrefix(pubDate string) string {
	layouts := []string{
		time.RFC1123Z,
		time.RFC1123,
		time.RFC822Z,
		time.RFC822,
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, strings.TrimSpace(pubDate)); err == nil {
			return t.UTC().Format("2006-01-02")
		}
	}
	return time.Now().UTC().Format("2006-01-02")
}

func guessAudioExt(rawURL, mimeType string) string {
	if u, err := url.Parse(rawURL); err == nil {
		ext := strings.ToLower(path.Ext(u.Path))
		if AllowedMediaExtensions[ext] {
			return ext
		}
	}
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "audio/mp4", "audio/x-m4a", "audio/aac":
		return ".m4a"
	case "audio/ogg":
		return ".ogg"
	case "audio/flac":
		return ".flac"
	default:
		return ".mp3"
	}
}
