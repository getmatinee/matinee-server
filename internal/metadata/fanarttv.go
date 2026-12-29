// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Music artist backgrounds from fanart.tv, keyed by MusicBrainz artist id and never a metadata provider

package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var fanartTVThrottle requestThrottle

const fanartTVInterval = 500 * time.Millisecond

// The MusicBrainz id of The Beatles, which the key probe asks for so it needs no artist search
const fanartTVProbeMBID = "b10bbbfc-cf9e-42e0-be17-e2c3e1d2600d"

type FanartTVProvider struct {
	providerContext
	client *http.Client
	apiKey string
	mb     *MusicBrainzProvider
}

func NewFanartTVProvider(apiKey string) *FanartTVProvider {
	return &FanartTVProvider{
		client: providerHTTPClient,
		apiKey: strings.TrimSpace(apiKey),
		mb:     NewMusicBrainzProvider(),
	}
}

// The embedded MusicBrainz artist lookup has to follow the same context
func (p *FanartTVProvider) setContext(ctx context.Context) {
	p.ctx = ctx
	p.mb = scoped(p.mb, ctx)
}

// Empty when the search finds nothing convincing, a score below 90 of 100
func (p *FanartTVProvider) resolveArtistMBID(artist string) string {
	q := url.Values{}
	q.Set("query", "artist:"+artist)
	q.Set("limit", "1")
	q.Set("fmt", "json")
	data, err := p.mb.get(p.mb.baseURL + "/artist?" + q.Encode())
	if err != nil {
		return ""
	}
	var resp struct {
		Artists []struct {
			ID    string `json:"id"`
			Score int    `json:"score"`
		} `json:"artists"`
	}
	if json.Unmarshal(data, &resp) != nil || len(resp.Artists) == 0 || resp.Artists[0].Score < 90 {
		return ""
	}
	return resp.Artists[0].ID
}

func (p *FanartTVProvider) musicURL(mbid string) string {
	return fmt.Sprintf("https://webservice.fanart.tv/v3/music/%s?api_key=%s",
		url.PathEscape(mbid), url.QueryEscape(p.apiKey))
}

// 404 counts as accepted, since the service answers it for an artist it holds no imagery for
func (p *FanartTVProvider) ValidateKey(ctx context.Context) error {
	if p.apiKey == "" {
		return errors.New("fanart.tv API key is not configured")
	}
	_, err := fanartTVThrottle.get(ctx, fanartTVInterval, p.client, p.musicURL(fanartTVProbeMBID), jsonHeaders(), p.apiKey)
	if hasHTTPStatus(err, http.StatusUnauthorized, http.StatusForbidden) {
		return errors.New("fanart.tv rejected the API key")
	}
	if hasHTTPStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

func (p *FanartTVProvider) ArtistFanart(artist string) *string {
	if p.apiKey == "" {
		return nil
	}
	mbid := p.resolveArtistMBID(artist)
	if mbid == "" {
		return nil
	}
	data, err := fanartTVThrottle.get(p.ctx, fanartTVInterval, p.client, p.musicURL(mbid), jsonHeaders())
	if err != nil {
		return nil
	}
	var resp struct {
		ArtistBackground []struct {
			URL string `json:"url"`
		} `json:"artistbackground"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return nil
	}
	for _, bg := range resp.ArtistBackground {
		if u := strings.TrimSpace(bg.URL); u != "" {
			return &u
		}
	}
	return nil
}
