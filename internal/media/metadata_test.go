package media

import "testing"

func TestCleanTrackMetadata(t *testing.T) {
	cases := []struct {
		name       string
		rawTitle   string
		rawChannel string
		ytTrack    string
		ytArtist   string
		wantArtist string
		wantTitle  string
	}{
		{
			name:       "User Exact Example With Handle And Pipe Credits",
			rawTitle:   "@SaiAbhyankkar - Radhimaa (Music Video) | Bhagyashri Borse | Vivek | Thejo Bharathwaj | Think Indie",
			rawChannel: "Think Indie",
			wantArtist: "Sai Abhyankkar",
			wantTitle:  "Radhimaa",
		},
		{
			name:       "Standard Artist Dash Title With Official Video And 4K",
			rawTitle:   "M83 - Midnight City (Official Music Video) [4K]",
			rawChannel: "M83VEVO",
			wantArtist: "M83",
			wantTitle:  "Midnight City",
		},
		{
			name:       "YouTube Music Topic Channel With Structured Track And Artist",
			rawTitle:   "Instant Crush (Official Video)",
			rawChannel: "Daft Punk - Topic",
			ytTrack:    "Instant Crush",
			ytArtist:   "Daft Punk",
			wantArtist: "Daft Punk",
			wantTitle:  "Instant Crush",
		},
		{
			name:       "Title Only Uses Cleaned Topic Channel As Artist",
			rawTitle:   "Blinding Lights (Official Audio)",
			rawChannel: "The Weeknd - Topic",
			wantArtist: "The Weeknd",
			wantTitle:  "Blinding Lights",
		},
		{
			name:       "Handle Channel With Pipe Credits",
			rawTitle:   "Katchi Sera (Music Video) | Samyuktha | Think Indie",
			rawChannel: "@SaiAbhyankkar",
			wantArtist: "Sai Abhyankkar",
			wantTitle:  "Katchi Sera",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := CleanTrackMetadata(tc.rawTitle, tc.rawChannel, tc.ytTrack, tc.ytArtist)
			if got.Artist != tc.wantArtist || got.Title != tc.wantTitle {
				t.Fatalf("got Artist=%q Title=%q, want Artist=%q Title=%q",
					got.Artist, got.Title, tc.wantArtist, tc.wantTitle)
			}
		})
	}
}

func TestBuildAudiobookFolder(t *testing.T) {
	standalone := BuildAudiobookFolder("Andy Weir", "", "", "Project Hail Mary", "id1")
	if standalone != "Audiobooks/Andy Weir/Project Hail Mary" {
		t.Fatalf("unexpected standalone path: %q", standalone)
	}

	series := BuildAudiobookFolder("Frank Herbert", "Dune Chronicles", "2", "Dune Messiah", "id2")
	if series != "Audiobooks/Frank Herbert/Dune Chronicles/02 - Dune Messiah" {
		t.Fatalf("unexpected series path: %q", series)
	}
}
