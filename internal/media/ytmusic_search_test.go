package media

import (
	"testing"
)

func TestParseYouTubeMusicSongsJSON(t *testing.T) {
	sample := []byte(`{
	  "contents": {
	    "tabbedSearchResultsRenderer": {
	      "tabs": [{
	        "tabRenderer": {
	          "content": {
	            "sectionListRenderer": {
	              "contents": [{
	                "musicShelfRenderer": {
	                  "contents": [{
	                    "musicResponsiveListItemRenderer": {
	                      "playlistItemData": { "videoId": "BmRX2g6-iQI" },
	                      "thumbnail": {
	                        "musicThumbnailRenderer": {
	                          "thumbnail": {
	                            "thumbnails": [
	                              { "url": "https://yt3.googleusercontent.com/abc=w120-h120-l90-rj" }
	                            ]
	                          }
	                        }
	                      },
	                      "flexColumns": [
	                        { "musicResponsiveListItemFlexColumnRenderer": { "text": { "runs": [{ "text": "Radhimaa" }] } } },
	                        { "musicResponsiveListItemFlexColumnRenderer": { "text": { "runs": [
	                          { "text": "Sai Abhyankkar" },
	                          { "text": " • " },
	                          { "text": "Think Indie" },
	                          { "text": " • " },
	                          { "text": "4:20" }
	                        ] } } }
	                      ]
	                    }
	                  }]
	                }
	              }]
	            }
	          }
	        }
	      }]
	    }
	  }
	}`)

	res, err := ParseYouTubeMusicSongsJSON(sample, 10)
	if err != nil {
		t.Fatalf("ParseYouTubeMusicSongsJSON failed: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("expected 1 song, got %d", len(res))
	}
	got := res[0]
	if got.VideoID != "BmRX2g6-iQI" || got.Title != "Radhimaa" || got.Artist != "Sai Abhyankkar" || got.Album != "Think Indie" || got.DurationSec != 260 || !got.IsMusicOnly {
		t.Fatalf("unexpected song result: %+v", got)
	}
	if got.Thumbnail != "https://yt3.googleusercontent.com/abc=w600-h600-l90-rj" {
		t.Fatalf("expected upscaled 600x600 thumb, got %q", got.Thumbnail)
	}
}

func TestRankMusicOnlyResults(t *testing.T) {
	items := []SearchResult{
		{VideoID: "mv1", Title: "Radhimaa (Music Video)", Artist: "Think Music India", DurationSec: 348},
		{VideoID: "8d1", Title: "Radhimaa 8D Audio", Artist: "8DxNation", DurationSec: 261},
		{VideoID: "top1", Title: "Radhimaa", Artist: "Sai Abhyankkar - Topic", DurationSec: 260},
	}
	ranked := RankMusicOnlyResults(items)
	if ranked[0].VideoID != "top1" {
		t.Fatalf("expected Topic studio audio first, got %+v", ranked)
	}
}
