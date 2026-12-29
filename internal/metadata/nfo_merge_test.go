// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Rewriting a rich foreign NFO must keep the elements Matinee does not model and never blank managed fields

package metadata

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const exampleEpisodeNFO = `<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<episodedetails>
  <plot>Bianca schleicht sich aus dem Haus.</plot>
  <lockdata>false</lockdata>
  <dateadded>2022-12-08 11:13:12</dateadded>
  <title>Das falsche Haus</title>
  <originaltitle>Won't Get Fooled Again</originaltitle>
  <director>Gil Junger</director>
  <rating>0</rating>
  <year>2009</year>
  <imdbid>tt1448779</imdbid>
  <tvdbid>874201</tvdbid>
  <runtime>22</runtime>
  <tvrageid>1064811218</tvrageid>
  <art>
    <poster>/media/serien/thumb.jpg</poster>
  </art>
  <actor>
    <name>Lindsey Shaw</name>
    <role>Kat Stratford</role>
    <type>Actor</type>
    <sortorder>0</sortorder>
    <thumb>/config/metadata/People/L/Lindsey Shaw/poster.jpg</thumb>
  </actor>
  <showtitle>10 Dinge, die ich an dir hasse</showtitle>
  <episode>3</episode>
  <season>1</season>
  <aired>2009-07-21</aired>
  <fileinfo>
    <streamdetails>
      <video>
        <codec>h264</codec>
      </video>
    </streamdetails>
  </fileinfo>
</episodedetails>`

func TestEpisodeNFOMergePreservesForeignData(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "episode.nfo")
	if err := os.WriteFile(nfoPath, []byte(exampleEpisodeNFO), 0o644); err != nil {
		t.Fatal(err)
	}

	aired := time.Date(2009, 7, 21, 0, 0, 0, 0, time.UTC)
	runtime := 22
	details := &EpisodeDetails{
		Name:          "Das falsche Haus (neu)",
		Overview:      "Neue Beschreibung von TMDB.",
		SeasonNumber:  1,
		EpisodeNumber: 3,
		AirDate:       &aired,
		Runtime:       &runtime,
	}
	if err := WriteEpisodeNFO(nfoPath, "10 Dinge, die ich an dir hasse", []EpisodeSidecar{{Details: *details}}, NFOMeta{}); err != nil {
		t.Fatalf("WriteEpisodeNFO: %v", err)
	}

	raw, err := os.ReadFile(nfoPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	for _, want := range []string{
		"<title>Das falsche Haus (neu)</title>",
		"<plot>Neue Beschreibung von TMDB.</plot>",
		"<aired>2009-07-21</aired>",
		"<year>2009</year>",
		"<originaltitle>Won't Get Fooled Again</originaltitle>",
		"<director>Gil Junger</director>",
		"<imdbid>tt1448779</imdbid>",
		"<tvdbid>874201</tvdbid>",
		"<tvrageid>1064811218</tvrageid>",
		"<name>Lindsey Shaw</name>",
		"<role>Kat Stratford</role>",
		"<codec>h264</codec>",
		"<dateadded>2022-12-08 11:13:12</dateadded>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rewritten NFO missing %s", want)
		}
	}
	if strings.Count(out, "<plot>") != 1 {
		t.Errorf("plot written %d times", strings.Count(out, "<plot>"))
	}
	if strings.Count(out, "<actor>") != 1 {
		t.Errorf("actor blocks = %d, want 1", strings.Count(out, "<actor>"))
	}
}

func TestEpisodeNFOMergeKeepsOldWhenNewEmpty(t *testing.T) {
	dir := t.TempDir()
	nfoPath := filepath.Join(dir, "episode.nfo")
	if err := os.WriteFile(nfoPath, []byte(exampleEpisodeNFO), 0o644); err != nil {
		t.Fatal(err)
	}

	details := &EpisodeDetails{Name: "", Overview: "", SeasonNumber: 1, EpisodeNumber: 3}
	if err := WriteEpisodeNFO(nfoPath, "10 Dinge, die ich an dir hasse", []EpisodeSidecar{{Details: *details}}, NFOMeta{}); err != nil {
		t.Fatalf("WriteEpisodeNFO: %v", err)
	}
	raw, err := os.ReadFile(nfoPath)
	if err != nil {
		t.Fatal(err)
	}
	out := string(raw)
	if !strings.Contains(out, "<title>Das falsche Haus</title>") {
		t.Error("empty new title must keep the old title")
	}
	if !strings.Contains(out, "<plot>Bianca schleicht sich aus dem Haus.</plot>") {
		t.Error("empty new plot must keep the old plot")
	}
}
