// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the artist record TheAudioDB delivers with its fanart

package metadata

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func audioDBArtistServer(t *testing.T, german string) *AudioDBProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"artists": [{"idArtist": "111239", "strArtist": "Rammstein", "strMusicBrainzID": "b2d122f9-eadb-4930-a196-8f221eeb0c66",
			"strArtistFanart": "https://img.example.test/fanart.jpg", "strArtistThumb": "https://img.example.test/thumb.jpg",
			"strCountry": "Germany", "strGenre": "Industrial Metal", "strWebsite": "www.rammstein.de", "intFormedYear": "1994",
			"intBornYear": "0", "intDiedYear": "", "strBiographyEN": "Rammstein is a German band.", "strBiographyDE": %q}]}`, german)
	}))
	t.Cleanup(srv.Close)
	return &AudioDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}
}

func TestArtistDetailsFollowTheLanguageAndFallBackToEnglish(t *testing.T) {
	p := audioDBArtistServer(t, "Rammstein ist eine deutsche Band.")
	details, err := p.ArtistDetails("Rammstein", "de-DE")
	if err != nil || details == nil {
		t.Fatalf("details=%v error=%v", details, err)
	}
	if details.Biography != "Rammstein ist eine deutsche Band." {
		t.Errorf("biography = %q, want the German text", details.Biography)
	}
	if details.Country != "Germany" || details.FormedYear != 1994 || details.BornYear != 0 || details.DiedYear != 0 || details.Genre != "Industrial Metal" {
		t.Errorf("facts = %+v", details)
	}
	if details.Website != "https://www.rammstein.de" {
		t.Errorf("website = %q, want a scheme added", details.Website)
	}
	if details.Fanart == nil || *details.Fanart != "https://img.example.test/fanart.jpg" || details.ThumbURL == nil {
		t.Errorf("images = %v and %v", details.Fanart, details.ThumbURL)
	}

	english := audioDBArtistServer(t, "")
	details, err = english.ArtistDetails("Rammstein", "de-DE")
	if err != nil || details == nil || details.Biography != "Rammstein is a German band." {
		t.Errorf("without a German text the biography = %+v, error %v", details, err)
	}
	if unknown, err := english.ArtistDetails("Somebody Else", "de-DE"); err != nil || unknown != nil {
		t.Errorf("an artist the answer does not name gave %+v, error %v", unknown, err)
	}
}

func TestAnArtistAProviderCouldNotAnswerForIsAskedAgain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }))
	t.Cleanup(srv.Close)
	resume := func() { audioDBThrottle.busyUntil = time.Time{} }
	t.Cleanup(resume)
	f := &MetadataFetcher{audiodb: &AudioDBProvider{APIKey: "test", client: srv.Client(), baseURL: srv.URL}}
	f.settings.Providers.AudioDBAPIKey = "test-" + srv.URL
	if details, err := f.ArtistDetails("Rammstein"); details != nil || err == nil {
		t.Fatalf("a refused request answered %+v without an error", details)
	}
	resume()
	f.audiodb = audioDBArtistServer(t, "")
	if details, err := f.ArtistDetails("Rammstein"); details == nil || err != nil {
		t.Error("the refusal was remembered as an unknown artist")
	}
}

// Names typed on a Mac arrive with the accent as a letter of its own
func TestSplitAccentsNameTheSameTitleAndArtist(t *testing.T) {
	split, whole := "Ame\u0301lie", "Am\u00e9lie"
	if normalizeTitle(split) != normalizeTitle(whole) {
		t.Errorf("titles compare as %q and %q", normalizeTitle(split), normalizeTitle(whole))
	}
	if ArtistKey(split) != ArtistKey(whole) {
		t.Errorf("artists are stored as %q and %q", ArtistKey(split), ArtistKey(whole))
	}
}

func TestOnlyAnAnswerAboutTheItemDecidesAboutIt(t *testing.T) {
	cases := map[string]struct {
		err        error
		unanswered bool
	}{
		"no error":                {nil, false},
		"an unknown entry":        {&httpStatusError{Status: http.StatusNotFound}, false},
		"a broken entry":          {&httpStatusError{Status: http.StatusInternalServerError}, false},
		"no connection":           {errors.New("dial tcp: no such host"), true},
		"a refused key":           {&httpStatusError{Status: http.StatusUnauthorized}, true},
		"a busy provider":         {&httpStatusError{Status: http.StatusTooManyRequests}, true},
		"a provider that is down": {&httpStatusError{Status: http.StatusBadGateway}, true},
	}
	for name, c := range cases {
		if got := Unanswered(c.err); got != c.unanswered {
			t.Errorf("%s: unanswered = %v, want %v", name, got, c.unanswered)
		}
	}
}
