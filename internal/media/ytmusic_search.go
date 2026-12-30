package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	ytMusicSearchEndpoint = "https://music.youtube.com/youtubei/v1/search?prettyPrint=false"
	// Official YouTube Music "Songs" filter param (pure studio audio tracks, no music videos).
	ytMusicSongsFilterParam = "EgWKAQIIAWoKEAkQBRAKEAMQBA%3D%3D"
)

var (
	ytmThumbSizeRe = regexp.MustCompile(`=w\d+-h\d+[^&\s]*$`)
	ytmPlaysRe     = regexp.MustCompile(`(?i)\b\d[\d.,]*[KMB]?\s+plays?\b`)
)

// SearchYouTubeMusicSongs queries YouTube Music's Songs-only search endpoint directly
// in pure Go, returning studio audio tracks with clean artist/album metadata and square cover art
// (avoiding music videos with dialogue intros, skits, or credits).
func SearchYouTubeMusicSongs(ctx context.Context, client *http.Client, endpoint, query string, limit int) ([]SearchResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, nil
	}
	if endpoint == "" {
		endpoint = ytMusicSearchEndpoint
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if limit <= 0 || limit > 25 {
		limit = 12
	}

	payload := map[string]any{
		"context": map[string]any{
			"client": map[string]any{
				"clientName":    "WEB_REMIX",
				"clientVersion": "1.20260101.01.00",
				"hl":            "en",
				"gl":            "US",
			},
		},
		"query":  query,
		"params": ytMusicSongsFilterParam,
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Origin", "https://music.youtube.com")
	req.Header.Set("Referer", "https://music.youtube.com/")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("YouTube Music API HTTP %d", resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return nil, err
	}
	return ParseYouTubeMusicSongsJSON(data, limit)
}

// ParseYouTubeMusicSongsJSON extracts song SearchResults from a WEB_REMIX youtubei search response.
func ParseYouTubeMusicSongsJSON(raw []byte, limit int) ([]SearchResult, error) {
	var doc struct {
		Contents struct {
			TabbedSearchResultsRenderer struct {
				Tabs []struct {
					TabRenderer struct {
						Content struct {
							SectionListRenderer struct {
								Contents []struct {
									MusicShelfRenderer *struct {
										Contents []struct {
											MusicResponsiveListItemRenderer *struct {
												PlaylistItemData struct {
													VideoID string `json:"videoId"`
												} `json:"playlistItemData"`
												Overlay struct {
													MusicItemThumbnailOverlayRenderer struct {
														Content struct {
															MusicPlayButtonRenderer struct {
																PlayNavigationEndpoint struct {
																	WatchEndpoint struct {
																		VideoID string `json:"videoId"`
																	} `json:"watchEndpoint"`
																} `json:"playNavigationEndpoint"`
															} `json:"musicPlayButtonRenderer"`
														} `json:"content"`
													} `json:"musicItemThumbnailOverlayRenderer"`
												} `json:"overlay"`
												Thumbnail struct {
													MusicThumbnailRenderer struct {
														Thumbnail struct {
															Thumbnails []struct {
																URL string `json:"url"`
															} `json:"thumbnails"`
														} `json:"thumbnail"`
													} `json:"musicThumbnailRenderer"`
												} `json:"thumbnail"`
												FlexColumns []struct {
													MusicResponsiveListItemFlexColumnRenderer struct {
														Text struct {
															Runs []struct {
																Text string `json:"text"`
															} `json:"runs"`
														} `json:"text"`
													} `json:"musicResponsiveListItemFlexColumnRenderer"`
												} `json:"flexColumns"`
											} `json:"musicResponsiveListItemRenderer"`
										} `json:"contents"`
									} `json:"musicShelfRenderer"`
								} `json:"contents"`
							} `json:"sectionListRenderer"`
						} `json:"content"`
					} `json:"tabRenderer"`
				} `json:"tabs"`
			} `json:"tabbedSearchResultsRenderer"`
		} `json:"contents"`
	}

	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}

	seen := make(map[string]struct{})
	var results []SearchResult

	for _, tab := range doc.Contents.TabbedSearchResultsRenderer.Tabs {
		for _, sec := range tab.TabRenderer.Content.SectionListRenderer.Contents {
			if sec.MusicShelfRenderer == nil {
				continue
			}
			for _, item := range sec.MusicShelfRenderer.Contents {
				r := item.MusicResponsiveListItemRenderer
				if r == nil {
					continue
				}
				vid := strings.TrimSpace(r.PlaylistItemData.VideoID)
				if vid == "" {
					vid = strings.TrimSpace(r.Overlay.MusicItemThumbnailOverlayRenderer.Content.MusicPlayButtonRenderer.PlayNavigationEndpoint.WatchEndpoint.VideoID)
				}
				if vid == "" {
					continue
				}
				if _, dup := seen[vid]; dup {
					continue
				}
				seen[vid] = struct{}{}

				var title string
				if len(r.FlexColumns) > 0 {
					var b strings.Builder
					for _, run := range r.FlexColumns[0].MusicResponsiveListItemFlexColumnRenderer.Text.Runs {
						b.WriteString(run.Text)
					}
					title = strings.TrimSpace(b.String())
				}
				if title == "" {
					continue
				}

				var metaLine string
				if len(r.FlexColumns) > 1 {
					var b strings.Builder
					for _, run := range r.FlexColumns[1].MusicResponsiveListItemFlexColumnRenderer.Text.Runs {
						b.WriteString(run.Text)
					}
					metaLine = strings.TrimSpace(b.String())
				}
				artist, album, durSec := parseYTMusicMetaLine(metaLine)
				if artist == "" {
					artist = "YouTube Music"
				}

				thumb := ""
				thumbs := r.Thumbnail.MusicThumbnailRenderer.Thumbnail.Thumbnails
				if len(thumbs) > 0 {
					thumb = UpgradeYTMusicThumbURL(thumbs[len(thumbs)-1].URL)
				}

				results = append(results, SearchResult{
					VideoID:     vid,
					Title:       title,
					Artist:      artist,
					Album:       album,
					DurationSec: durSec,
					Thumbnail:   thumb,
					URL:         "https://music.youtube.com/watch?v=" + vid,
					IsMusicOnly: true,
				})
				if limit > 0 && len(results) >= limit {
					return results, nil
				}
			}
		}
	}
	return results, nil
}

// UpgradeYTMusicThumbURL bumps small 120x120 YouTube Music thumbnails to crisp 600x600 square studio covers.
func UpgradeYTMusicThumbURL(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	if strings.Contains(u, "googleusercontent.com") && ytmThumbSizeRe.MatchString(u) {
		return ytmThumbSizeRe.ReplaceAllString(u, "=w600-h600-l90-rj")
	}
	return u
}

func parseYTMusicMetaLine(line string) (artist, album string, durSec int) {
	if line == "" {
		return "", "", 0
	}
	rawParts := strings.Split(line, "•")
	var parts []string
	for _, p := range rawParts {
		s := strings.TrimSpace(p)
		if s == "" || strings.EqualFold(s, "Song") || ytmPlaysRe.MatchString(s) {
			continue
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return "", "", 0
	}
	// Check if last part is a duration like "4:20" or "1:02:15"
	if d, ok := parseDurationClock(parts[len(parts)-1]); ok {
		durSec = d
		parts = parts[:len(parts)-1]
	}
	if len(parts) >= 1 {
		artist = parts[0]
	}
	if len(parts) >= 2 {
		album = parts[1]
	}
	return artist, album, durSec
}

func parseDurationClock(s string) (int, bool) {
	fields := strings.Split(strings.TrimSpace(s), ":")
	if len(fields) < 2 || len(fields) > 3 {
		return 0, false
	}
	total := 0
	for _, f := range fields {
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 {
			return 0, false
		}
		total = total*60 + n
	}
	return total, total > 0
}

// RankMusicOnlyResults scores fallback yt-dlp search results so pure studio audio / Topic tracks
// rise above music videos, promos, reactions, 8D remixes, and multi-hour compilations.
func RankMusicOnlyResults(items []SearchResult) []SearchResult {
	if len(items) <= 1 {
		return items
	}
	type scored struct {
		item  SearchResult
		score int
		idx   int
	}
	list := make([]scored, len(items))
	for i, it := range items {
		s := 0
		tl := strings.ToLower(it.Title)
		al := strings.ToLower(it.Artist)

		if strings.HasSuffix(al, " - topic") {
			s += 40
		}
		if strings.Contains(tl, "official audio") || strings.Contains(tl, "audio song") || strings.Contains(tl, "full audio") {
			s += 20
		}
		if strings.Contains(tl, "lyric") {
			s += 6
		}
		for _, bad := range []string{"music video", "official video", "official mv", "promo", "teaser", "trailer", "reaction", "behind the scenes", "interview", "fan made", "8d audio", "8d ", "slowed", "reverb", "1 hour", "full concert", "live at"} {
			if strings.Contains(tl, bad) {
				s -= 25
			}
		}
		if it.DurationSec > 12*60 {
			s -= 15
		}
		list[i] = scored{item: it, score: s, idx: i}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return list[i].idx < list[j].idx
	})
	out := make([]SearchResult, len(list))
	for i, s := range list {
		out[i] = s.item
	}
	return out
}
