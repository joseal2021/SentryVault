package media

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"sentryvault/internal/config"
)

var validAudioExtRe = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

type subsonicEnvelope struct {
	Response struct {
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
		Playlists *struct {
			Playlist []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"playlist"`
		} `json:"playlists"`
		Playlist *struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Entry []struct {
				ID     string `json:"id"`
				Title  string `json:"title"`
				Artist string `json:"artist"`
				Suffix string `json:"suffix"`
				Size   int64  `json:"size"`
			} `json:"entry"`
		} `json:"playlist"`
	} `json:"subsonic-response"`
}

func (s *Syncer) syncSubsonic(ctx context.Context, src config.MediaSource, mediaRoot string) (SyncResult, error) {
	cfg := src.Subsonic
	if cfg == nil || strings.TrimSpace(cfg.ServerURL) == "" || strings.TrimSpace(cfg.Username) == "" {
		return SyncResult{}, errors.New("subsonic server_url and username are required")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	playlistsEnv, err := s.subsonicCall(ctx, baseURL, cfg, "getPlaylists", nil)
	if err != nil {
		return SyncResult{}, err
	}
	if playlistsEnv.Response.Playlists == nil {
		return SyncResult{}, nil
	}

	destBase := targetSubdir(mediaRoot, src.TargetFolder, "Playlists")
	var res SyncResult

	for _, pl := range playlistsEnv.Response.Playlists.Playlist {
		if !matchesNameFilter(pl.Name, cfg.PlaylistNames) {
			continue
		}

		detail, err := s.subsonicCall(ctx, baseURL, cfg, "getPlaylist", url.Values{"id": {pl.ID}})
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("playlist %q: %v", pl.Name, err))
			continue
		}
		if detail.Response.Playlist == nil {
			continue
		}

		plDir := filepath.Join(destBase, sanitizeSegment(pl.Name))
		if err := os.MkdirAll(plDir, 0o755); err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}

		for idx, track := range detail.Response.Playlist.Entry {
			ext := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(track.Suffix), "."))
			if cfg.TranscodeMP3 || !validAudioExtRe.MatchString(ext) {
				ext = "mp3"
			}
			artist := sanitizeSegment(track.Artist)
			title := sanitizeSegment(track.Title)
			if title == "" {
				title = sanitizeSegment(track.ID)
			}
			if title == "" {
				title = fmt.Sprintf("track-%02d", idx+1)
			}
			var fname string
			if artist != "" {
				fname = fmt.Sprintf("%02d - %s - %s.%s", idx+1, artist, title, ext)
			} else {
				fname = fmt.Sprintf("%02d - %s.%s", idx+1, title, ext)
			}
			dstPath := filepath.Join(plDir, fname)

			if info, err := os.Stat(dstPath); err == nil && info.Size() > 0 {
				continue
			}

			endpoint := "download"
			params := url.Values{"id": {track.ID}}
			if cfg.TranscodeMP3 {
				endpoint = "stream"
				params.Set("format", "mp3")
				params.Set("maxBitRate", "192")
			}

			dlURL := buildSubsonicURL(baseURL, cfg, endpoint, params)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
			if err != nil {
				res.Errors = append(res.Errors, err.Error())
				continue
			}
			n, err := s.downloadToFile(ctx, req, dstPath)
			if err != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("track %q: %v", track.Title, err))
				continue
			}
			res.FilesAdded++
			res.BytesAdded += n
		}
	}

	return res, nil
}

func (s *Syncer) subsonicCall(ctx context.Context, baseURL string, cfg *config.SubsonicSource, method string, extra url.Values) (subsonicEnvelope, error) {
	apiCtx, cancel := context.WithTimeout(ctx, defaultAPIRequestTimeout)
	defer cancel()
	u := buildSubsonicURL(baseURL, cfg, method, extra)
	req, err := http.NewRequestWithContext(apiCtx, http.MethodGet, u, nil)
	if err != nil {
		return subsonicEnvelope{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return subsonicEnvelope{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return subsonicEnvelope{}, fmt.Errorf("subsonic %s HTTP %d", method, resp.StatusCode)
	}
	var env subsonicEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		return subsonicEnvelope{}, err
	}
	if env.Response.Status != "ok" {
		msg := "unknown subsonic error"
		if env.Response.Error != nil && env.Response.Error.Message != "" {
			msg = env.Response.Error.Message
		}
		return env, errors.New(msg)
	}
	return env, nil
}

func buildSubsonicURL(baseURL string, cfg *config.SubsonicSource, method string, extra url.Values) string {
	saltBytes := make([]byte, 8)
	_, _ = rand.Read(saltBytes)
	salt := hex.EncodeToString(saltBytes)
	sum := md5.Sum([]byte(cfg.Password + salt))
	token := hex.EncodeToString(sum[:])

	q := url.Values{}
	for k, vals := range extra {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	q.Set("u", cfg.Username)
	q.Set("t", token)
	q.Set("s", salt)
	q.Set("v", "1.16.1")
	q.Set("c", "SentryVault")
	q.Set("f", "json")

	return fmt.Sprintf("%s/rest/%s.view?%s", baseURL, method, q.Encode())
}

func matchesNameFilter(name string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		if strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}
