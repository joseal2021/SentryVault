package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"sentryvault/internal/config"
)

type absLibraryItem struct {
	ID    string `json:"id"`
	Media struct {
		CoverPath string  `json:"coverPath"`
		Duration  float64 `json:"duration"`
		Metadata  struct {
			Title         string `json:"title"`
			AuthorName    string `json:"authorName"`
			NarratorName  string `json:"narratorName"`
			SeriesName    string `json:"seriesName"`
			PublishedYear string `json:"publishedYear"`
			Series        []struct {
				Name     string `json:"name"`
				Sequence string `json:"sequence"`
			} `json:"series"`
		} `json:"metadata"`
		AudioFiles []struct {
			Ino      string  `json:"ino"`
			Duration float64 `json:"duration"`
			Metadata struct {
				Filename string `json:"filename"`
				Size     int64  `json:"size"`
			} `json:"metadata"`
		} `json:"audioFiles"`
		Chapters []AudioChapter `json:"chapters"`
	} `json:"media"`
}

func (s *Syncer) syncAudiobookshelf(ctx context.Context, src config.MediaSource, mediaRoot string) (SyncResult, error) {
	cfg := src.Audiobookshelf
	if cfg == nil || strings.TrimSpace(cfg.ServerURL) == "" || strings.TrimSpace(cfg.APIKey) == "" {
		return SyncResult{}, errors.New("audiobookshelf server_url and api_key are required")
	}

	baseURL := strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	itemIDs, err := s.fetchABSItemIDs(ctx, baseURL, cfg)
	if err != nil {
		return SyncResult{}, err
	}

	destBase := targetSubdir(mediaRoot, src.TargetFolder, "Audiobooks")
	var res SyncResult

	for _, id := range itemIDs {
		item, err := s.fetchABSItemDetail(ctx, baseURL, cfg.APIKey, id)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("item %s: %v", id, err))
			continue
		}

		author := strings.TrimSpace(item.Media.Metadata.AuthorName)
		if author == "" {
			author = "Unknown Author"
		}
		title := strings.TrimSpace(item.Media.Metadata.Title)
		if title == "" {
			title = sanitizeSegment(item.ID)
		}
		seriesName, seriesSeq := extractABSSeries(item)
		folderRel := BuildAudiobookFolder(author, seriesName, seriesSeq, title, item.ID)
		// Preserve custom target folder root if configured
		relSub := strings.TrimPrefix(folderRel, "Audiobooks/")
		bookDir := filepath.Join(destBase, filepath.FromSlash(relSub))
		if err := os.MkdirAll(bookDir, 0o755); err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}

		for idx, af := range item.Media.AudioFiles {
			if af.Ino == "" {
				continue
			}
			fname := NormalizeTeslaAudiobookFilename(sanitizeFilename(af.Metadata.Filename))
			if fname == "" {
				safeTitle := sanitizeSegment(title)
				if safeTitle == "" {
					safeTitle = "chapter"
				}
				fname = fmt.Sprintf("%02d - %s.m4a", idx+1, safeTitle)
			}
			dstPath := filepath.Join(bookDir, fname)

			// Skip if already downloaded with matching or non-zero size
			if info, err := os.Stat(dstPath); err == nil {
				if af.Metadata.Size > 0 && info.Size() == af.Metadata.Size {
					continue
				}
				if af.Metadata.Size == 0 && info.Size() > 0 {
					continue
				}
			}

			dlURL := fmt.Sprintf("%s/api/items/%s/file/%s", baseURL, url.PathEscape(item.ID), url.PathEscape(af.Ino))
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
			if err != nil {
				res.Errors = append(res.Errors, err.Error())
				continue
			}
			req.Header.Set("Authorization", "Bearer "+cfg.APIKey)

			n, err := s.downloadToFile(ctx, req, dstPath)
			if err != nil {
				res.Errors = append(res.Errors, fmt.Sprintf("%s/%s: %v", title, fname, err))
				continue
			}
			res.FilesAdded++
			res.BytesAdded += n
		}
	}

	return res, nil
}

func (s *Syncer) fetchABSItemIDs(ctx context.Context, baseURL string, cfg *config.AudiobookshelfSource) ([]string, error) {
	if cfg.OnlyInProgress {
		var resp struct {
			LibraryItems []struct {
				ID string `json:"id"`
			} `json:"libraryItems"`
		}
		if err := s.getABSJSON(ctx, baseURL+"/api/me/items-in-progress", cfg.APIKey, &resp); err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(resp.LibraryItems))
		for _, it := range resp.LibraryItems {
			ids = append(ids, it.ID)
		}
		return ids, nil
	}

	if strings.TrimSpace(cfg.CollectionID) != "" {
		var resp struct {
			Books []struct {
				ID string `json:"id"`
			} `json:"books"`
		}
		endpoint := fmt.Sprintf("%s/api/collections/%s", baseURL, url.PathEscape(strings.TrimSpace(cfg.CollectionID)))
		if err := s.getABSJSON(ctx, endpoint, cfg.APIKey, &resp); err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(resp.Books))
		for _, b := range resp.Books {
			ids = append(ids, b.ID)
		}
		return ids, nil
	}

	if strings.TrimSpace(cfg.LibraryID) == "" {
		return nil, errors.New("audiobookshelf requires library_id, collection_id, or only_in_progress=true")
	}

	var resp struct {
		Results []struct {
			ID string `json:"id"`
		} `json:"results"`
	}
	endpoint := fmt.Sprintf("%s/api/libraries/%s/items", baseURL, url.PathEscape(strings.TrimSpace(cfg.LibraryID)))
	if err := s.getABSJSON(ctx, endpoint, cfg.APIKey, &resp); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(resp.Results))
	for _, r := range resp.Results {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (s *Syncer) fetchABSItemDetail(ctx context.Context, baseURL, apiKey, itemID string) (absLibraryItem, error) {
	var item absLibraryItem
	endpoint := fmt.Sprintf("%s/api/items/%s", baseURL, url.PathEscape(itemID))
	err := s.getABSJSON(ctx, endpoint, apiKey, &item)
	return item, err
}

func (s *Syncer) getABSJSON(ctx context.Context, endpoint, apiKey string, out any) error {
	apiCtx, cancel := context.WithTimeout(ctx, defaultAPIRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(apiCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("audiobookshelf %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
