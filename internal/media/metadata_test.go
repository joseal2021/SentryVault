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
	// Default car-friendly layout ("series"): Audiobooks/<Series>/<01 - Book> or Audiobooks/<Book>
	standalone := BuildAudiobookFolder("Andy Weir", "", "", "Project Hail Mary", "id1")
	if standalone != "Audiobooks/Project Hail Mary" {
		t.Fatalf("unexpected standalone path: %q", standalone)
	}

	series := BuildAudiobookFolder("Frank Herbert", "Dune Chronicles", "2", "Dune Messiah", "id2")
	if series != "Audiobooks/Dune Chronicles/02 - Dune Messiah" {
		t.Fatalf("unexpected series path: %q", series)
	}

	hp := BuildAudiobookFolder("J.K. Rowling", "Harry Potter", "4", "Harry Potter and the Goblet of Fire, Book 4 (Unabridged)", "id3")
	if hp != "Audiobooks/Harry Potter/04 - Harry Potter and the Goblet of Fire" {
		t.Fatalf("unexpected Harry Potter folder path: %q", hp)
	}

	pj := BuildAudiobookFolder("Rick Riordan", "Percy Jackson", "1", "The Lightning Thief: Percy Jackson, Book 1", "id4")
	if pj != "Audiobooks/Percy Jackson/01 - The Lightning Thief" {
		t.Fatalf("unexpected Percy Jackson folder path: %q", pj)
	}

	// Optional nested author layout ("author"): Audiobooks/<Author>/<Series>/<01 - Book>
	authorSeries := BuildAudiobookFolderWithLayout("author", "Frank Herbert", "Dune Chronicles", "2", "Dune Messiah", "id2")
	if authorSeries != "Audiobooks/Frank Herbert/Dune Chronicles/02 - Dune Messiah" {
		t.Fatalf("unexpected author-layout path: %q", authorSeries)
	}
}

func TestInferSeriesFromTitle(t *testing.T) {
	cases := []struct {
		title  string
		series string
		seq    string
	}{
		{"The Lightning Thief: Percy Jackson, Book 1", "Percy Jackson", "1"},
		{"The Titan's Curse: Percy Jackson, Book 3", "Percy Jackson", "3"},
		{"Harry Potter and the Chamber of Secrets, Book 2", "Harry Potter", "2"},
		{"Dune (Dune Chronicles, Book 1)", "Dune Chronicles", "1"},
		{"Blood Meridian", "", ""},
	}
	for _, tc := range cases {
		s, q := InferSeriesFromTitle(tc.title)
		if s != tc.series || q != tc.seq {
			t.Fatalf("InferSeriesFromTitle(%q) = (%q, %q), want (%q, %q)", tc.title, s, q, tc.series, tc.seq)
		}
	}
}
