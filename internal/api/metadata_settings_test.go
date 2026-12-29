// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests pruning of providers without keys, the secret fields of the metadata settings endpoint and the provider key test

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func TestPruneUnconfiguredProviders(t *testing.T) {
	keys := models.MetadataProviderKeys{TMDBAPIKey: "tm-key", TVDBAPIKey: "tv-key"}

	kept, warnings := pruneUnconfiguredProviders([]string{"local", "tvdb", "tmdb"}, keys)
	if !reflect.DeepEqual(kept, []string{"local", "tvdb", "tmdb"}) || len(warnings) != 0 {
		t.Errorf("configured providers pruned: kept=%v warnings=%v", kept, warnings)
	}

	kept, warnings = pruneUnconfiguredProviders([]string{"local", "omdb", "tmdb"}, keys)
	if !reflect.DeepEqual(kept, []string{"local", "tmdb"}) {
		t.Errorf("omdb should be pruned, kept=%v", kept)
	}
	if len(warnings) != 1 || warnings[0].Provider != "omdb" || warnings[0].Reason != "api_key_missing" {
		t.Errorf("unexpected warnings %v", warnings)
	}

	kept, warnings = pruneUnconfiguredProviders([]string{"local", "musicbrainz", "my-plugin"}, models.MetadataProviderKeys{})
	if !reflect.DeepEqual(kept, []string{"local", "musicbrainz", "my-plugin"}) || len(warnings) != 0 {
		t.Errorf("exempt providers pruned: kept=%v warnings=%v", kept, warnings)
	}

	// TheAudioDB works without a key, so a keyless install must keep it selectable
	kept, warnings = pruneUnconfiguredProviders([]string{"audiodb"}, models.MetadataProviderKeys{})
	if !reflect.DeepEqual(kept, []string{"audiodb"}) || len(warnings) != 0 {
		t.Errorf("keyless provider pruned: kept=%v warnings=%v", kept, warnings)
	}

	// Discogs refuses every search without a token, so it leaves the priority until one is stored
	kept, warnings = pruneUnconfiguredProviders([]string{"musicbrainz", "discogs"}, models.MetadataProviderKeys{})
	if !reflect.DeepEqual(kept, []string{"musicbrainz"}) || len(warnings) != 1 || warnings[0].Provider != "discogs" {
		t.Errorf("Discogs without a token: kept=%v warnings=%v", kept, warnings)
	}
	kept, _ = pruneUnconfiguredProviders([]string{"musicbrainz", "discogs"}, models.MetadataProviderKeys{DiscogsToken: "token"})
	if !reflect.DeepEqual(kept, []string{"musicbrainz", "discogs"}) {
		t.Errorf("Discogs with a token was pruned: kept=%v", kept)
	}

	kept, warnings = pruneUnconfiguredProviders([]string{"tmdb", "omdb"}, models.MetadataProviderKeys{})
	if len(kept) != 0 || len(warnings) != 2 {
		t.Errorf("expected all pruned, kept=%v warnings=%v", kept, warnings)
	}

	kept, warnings = pruneUnconfiguredProviders([]string{"tvdb"}, models.MetadataProviderKeys{TVDBAPIKey: "k"})
	if !reflect.DeepEqual(kept, []string{"tvdb"}) || len(warnings) != 0 {
		t.Errorf("tvdb with key should survive without a PIN: kept=%v warnings=%v", kept, warnings)
	}

	kept, _ = pruneUnconfiguredProviders([]string{"omdb"}, models.MetadataProviderKeys{OMDbAPIKey: "   "})
	if len(kept) != 0 {
		t.Errorf("whitespace key should count as missing, kept=%v", kept)
	}
}

// Fresh installs must read back what a save would persist, or keyed providers show as enabled until Save
func TestMetadataSettingsReadPathPrunesLikeSave(t *testing.T) {
	server := &Server{db: dbtest.Open(t), config: &config.Config{JWTSecret: "metadata-settings-test"}}

	saved, _ := effectiveProviderPriority(defaultProviderPriority(), models.MetadataProviderKeys{})
	got := server.currentMetadataSettings().ProviderPriority
	if !reflect.DeepEqual(got, saved) {
		t.Errorf("read returns %v, a save would persist %v", got, saved)
	}
	for _, provider := range []string{"tmdb", "tvdb", "omdb"} {
		if slices.Contains(got, provider) {
			t.Errorf("%s is enabled without a key: %v", provider, got)
		}
	}

	// The stored list keeps every default, so the key alone decides which of them a read hands back
	keyed := defaultMetadataSettings()
	keyed.Providers.TMDBAPIKey = "tm-key"
	if err := server.persistMetadataSettings(keyed); err != nil {
		t.Fatalf("persist metadata settings: %v", err)
	}
	got = server.currentMetadataSettings().ProviderPriority
	if !slices.Contains(got, "tmdb") {
		t.Errorf("a configured tmdb key should survive the prune: %v", got)
	}
	if slices.Contains(got, "tvdb") {
		t.Errorf("tvdb has no key and must stay disabled: %v", got)
	}
}

// The badges ride along with the settings, so the payload has to stay flat
func TestMetadataSettingsResponseCarriesProviderCapabilities(t *testing.T) {
	f := newAuthzFixture(t)
	// The scratch database is shared by the whole package, so the keyless start is set up here
	f.exec(`DELETE FROM app_settings WHERE key = 'metadata'`)
	f.server.metadataSettings = settingCache[models.MetadataSettings]{}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'metadata'`) })

	recorder := f.do(t, http.MethodGet, "/api/settings/metadata", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET metadata settings answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		ProviderPriority []string                 `json:"provider_priority"`
		ProvidersStatus  []metadataProviderStatus `json:"providers_status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(body.ProviderPriority) == 0 {
		t.Fatalf("the settings fields must stay inlined: %s", recorder.Body.String())
	}
	want := map[string]metadataProviderStatus{
		"tmdb":     {ID: "tmdb", RequiresKey: true, Configured: false},
		"audiodb":  {ID: "audiodb", RequiresKey: false, Configured: false, Optional: true},
		"discogs":  {ID: "discogs", RequiresKey: true, Configured: false},
		"tvdb_pin": {ID: "tvdb_pin", RequiresKey: false, Configured: false, Optional: true},
		"fanarttv": {ID: "fanarttv", RequiresKey: true, Configured: false},
	}
	for _, status := range body.ProvidersStatus {
		if expected, ok := want[status.ID]; ok && status != expected {
			t.Errorf("%s status = %+v, want %+v", status.ID, status, expected)
		}
		delete(want, status.ID)
	}
	if len(want) > 0 {
		t.Errorf("providers missing from the response: %v", want)
	}
}

// Per-library priorities persist as picked, so the merge is the second place a keyless provider could slip in
func TestLibraryOverrideCannotEnableAKeylessProvider(t *testing.T) {
	override := &models.MetadataLibrarySettings{ProviderPriority: []string{"local", "tmdb", "omdb"}}

	merged := mergeMetadataSettings(defaultMetadataSettings(), override)
	if !reflect.DeepEqual(merged.ProviderPriority, []string{"local"}) {
		t.Errorf("override enabled keyless providers: %v", merged.ProviderPriority)
	}

	base := defaultMetadataSettings()
	base.Providers.OMDbAPIKey = "om-key"
	merged = mergeMetadataSettings(base, override)
	if !reflect.DeepEqual(merged.ProviderPriority, []string{"local", "omdb"}) {
		t.Errorf("override with an omdb key = %v, want [local omdb]", merged.ProviderPriority)
	}
}

// An optional key never gates the provider, so its status reports whether a value is stored
func TestOptionalProviderStatusReflectsStoredKeys(t *testing.T) {
	keys := models.MetadataProviderKeys{AudioDBAPIKey: "adb", TVDBPin: "1234"}
	got := map[string]metadataProviderStatus{}
	for _, status := range metadataProvidersStatus(keys, models.MetadataProviderKeys{}) {
		got[status.ID] = status
	}
	cases := []struct {
		id         string
		configured bool
	}{
		{"audiodb", true},
		{"tvdb_pin", true},
	}
	for _, tc := range cases {
		status, ok := got[tc.id]
		if !ok || !status.Optional || status.RequiresKey || status.Configured != tc.configured {
			t.Errorf("%s status = %+v, want optional and configured=%v", tc.id, status, tc.configured)
		}
	}
	for _, id := range []string{"tmdb", "discogs"} {
		if status := got[id]; status.Optional || !status.RequiresKey {
			t.Errorf("%s needs its key and must not be optional: %+v", id, status)
		}
	}
}

func metadataProbeFixture(t *testing.T) *authzFixture {
	t.Helper()
	f := newAuthzFixture(t)
	f.exec(`DELETE FROM app_settings WHERE key = 'metadata'`)
	f.server.metadataSettings = settingCache[models.MetadataSettings]{}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'metadata'`) })
	return f
}

func (f *authzFixture) putMetadata(t *testing.T, body string) {
	t.Helper()
	recorder := f.do(t, http.MethodPut, "/api/settings/metadata", body, f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT metadata settings answered %d: %s", recorder.Code, recorder.Body.String())
	}
}

func withDefaultProviderKeys(t *testing.T, keys models.MetadataProviderKeys) {
	t.Helper()
	previous := defaultProviderKeys
	defaultProviderKeys = func() models.MetadataProviderKeys { return keys }
	t.Cleanup(func() { defaultProviderKeys = previous })
}

func (f *authzFixture) storedMetadataRow(t *testing.T) string {
	t.Helper()
	var row string
	if err := f.db.QueryRow(`SELECT CAST(value AS TEXT) FROM app_settings WHERE key = 'metadata'`).Scan(&row); err != nil {
		t.Fatalf("read metadata row: %v", err)
	}
	return row
}

func TestMetadataSecretWritesFollowTheContract(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		own       string
		effective string
	}{
		{"an absent field keeps the key", `{"providers":{}}`, "stored-key", "stored-key"},
		{"a left-out provider block keeps the key", `{"prefer_local":false}`, "stored-key", "stored-key"},
		{"the read mask keeps the key", `{"providers":{"tmdb_api_key":"********"}}`, "stored-key", "stored-key"},
		{"a null is no value and keeps the key", `{"providers":{"tmdb_api_key":null}}`, "stored-key", "stored-key"},
		{"an empty string clears the key and the default takes over", `{"providers":{"tmdb_api_key":""}}`, "", "default-key"},
		{"a new value overwrites the key", `{"providers":{"tmdb_api_key":"fresh-key"}}`, "fresh-key", "fresh-key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := metadataProbeFixture(t)
			withDefaultProviderKeys(t, models.MetadataProviderKeys{TMDBAPIKey: "default-key"})
			f.putMetadata(t, `{"providers":{"tmdb_api_key":"stored-key","discogs_token":"disc-token"}}`)
			f.putMetadata(t, tc.body)
			if own := f.server.storedMetadataSettings().Providers.TMDBAPIKey; own != tc.own {
				t.Errorf("own tmdb key = %q, want %q", own, tc.own)
			}
			keys := f.server.currentMetadataSettings().Providers
			if keys.TMDBAPIKey != tc.effective {
				t.Errorf("effective tmdb key = %q, want %q", keys.TMDBAPIKey, tc.effective)
			}
			if keys.DiscogsToken != "disc-token" {
				t.Errorf("an untouched secret changed to %q", keys.DiscogsToken)
			}
		})
	}
}

// The shared key works for every consumer but never shows up in what the admin can read
func TestDefaultKeyServesProvidersWithoutShowingIt(t *testing.T) {
	f := metadataProbeFixture(t)
	withDefaultProviderKeys(t, models.MetadataProviderKeys{TMDBAPIKey: "shared-tmdb-secret"})
	f.putMetadata(t, `{"providers":{"omdb_api_key":"own-omdb"}}`)

	if got := f.server.currentMetadataSettings().Providers.TMDBAPIKey; got != "shared-tmdb-secret" {
		t.Fatalf("consumers see tmdb key %q, want the default", got)
	}
	recorder := f.do(t, http.MethodGet, "/api/settings/metadata", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET metadata settings answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "shared-tmdb-secret") {
		t.Fatalf("the default key reached the response: %s", recorder.Body.String())
	}
	var body struct {
		Providers        models.MetadataProviderKeys `json:"providers"`
		ProviderPriority []string                    `json:"provider_priority"`
		ProvidersStatus  []metadataProviderStatus    `json:"providers_status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body.Providers.TMDBAPIKey != "" {
		t.Errorf("a provider on the default reads back %q, want empty", body.Providers.TMDBAPIKey)
	}
	status := map[string]metadataProviderStatus{}
	for _, entry := range body.ProvidersStatus {
		status[entry.ID] = entry
	}
	if tmdb := status["tmdb"]; !tmdb.Configured || !tmdb.DefaultKey {
		t.Errorf("tmdb status = %+v, want configured on the default key", tmdb)
	}
	if omdb := status["omdb"]; !omdb.Configured || omdb.DefaultKey {
		t.Errorf("omdb status = %+v, want configured on its own key", omdb)
	}
	if tvdb := status["tvdb"]; tvdb.Configured || tvdb.DefaultKey {
		t.Errorf("tvdb status = %+v, want unconfigured without a default", tvdb)
	}
	if !slices.Contains(body.ProviderPriority, "tmdb") {
		t.Errorf("priority %v dropped tmdb although the default key serves it", body.ProviderPriority)
	}
}

func TestDefaultKeyNeverReachesTheRow(t *testing.T) {
	f := metadataProbeFixture(t)
	withDefaultProviderKeys(t, models.MetadataProviderKeys{TMDBAPIKey: "shared-tmdb-secret"})
	for _, body := range []string{`{"prefer_local":false}`, `{"providers":{"tmdb_api_key":"********"}}`, `{"providers":{"tmdb_api_key":""}}`} {
		f.putMetadata(t, body)
		if row := f.storedMetadataRow(t); strings.Contains(row, "shared-tmdb-secret") {
			t.Fatalf("after %s the default key sits in the row: %s", body, row)
		}
		f.server.metadataSettings = settingCache[models.MetadataSettings]{}
		if own := f.server.storedMetadataSettings().Providers.TMDBAPIKey; own != "" {
			t.Fatalf("after %s the row holds own tmdb key %q, want none", body, own)
		}
	}
}

func TestOwnKeysAreSealedInTheRow(t *testing.T) {
	f := metadataProbeFixture(t)
	f.putMetadata(t, `{"providers":{"tmdb_api_key":"own-plain-key","tvdb_pin":"9876"}}`)
	row := f.storedMetadataRow(t)
	for _, plain := range []string{"own-plain-key", "9876"} {
		if strings.Contains(row, plain) {
			t.Errorf("%q is stored as text: %s", plain, row)
		}
	}
	f.server.metadataSettings = settingCache[models.MetadataSettings]{}
	keys := f.server.storedMetadataSettings().Providers
	if keys.TMDBAPIKey != "own-plain-key" || keys.TVDBPin != "9876" {
		t.Errorf("a fresh load opened %+v", keys)
	}
}

// Changing JWT_SECRET makes the sealed keys unreadable, which reads as no key rather than as garbage
func TestKeySealedUnderAnotherSecretFallsBackToTheDefault(t *testing.T) {
	f := metadataProbeFixture(t)
	withDefaultProviderKeys(t, models.MetadataProviderKeys{TMDBAPIKey: "shared-tmdb-secret"})
	f.putMetadata(t, `{"providers":{"tmdb_api_key":"own-plain-key"}}`)
	previous := f.server.config.JWTSecret
	f.server.config.JWTSecret = previous + "-rotated"
	t.Cleanup(func() { f.server.config.JWTSecret = previous })
	f.server.metadataSettings = settingCache[models.MetadataSettings]{}

	if own := f.server.storedMetadataSettings().Providers.TMDBAPIKey; own != "" {
		t.Errorf("own key under the wrong secret = %q, want none", own)
	}
	if effective := f.server.currentMetadataSettings().Providers.TMDBAPIKey; effective != "shared-tmdb-secret" {
		t.Errorf("effective key = %q, want the default", effective)
	}
}

// Every stored secret reads back as the same constant, so nothing about its length or edges leaks
func TestMetadataSecretsReadBackMasked(t *testing.T) {
	f := metadataProbeFixture(t)
	f.putMetadata(t, `{"providers":{"tmdb_api_key":"42abcdefghijklmnopqrstuvwxyzd5","tvdb_pin":"12","omdb_api_key":"k"}}`)

	recorder := f.do(t, http.MethodGet, "/api/settings/metadata", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET metadata settings answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		Providers       models.MetadataProviderKeys `json:"providers"`
		ProvidersStatus []metadataProviderStatus    `json:"providers_status"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	for name, got := range map[string]string{"tmdb": body.Providers.TMDBAPIKey, "tvdb_pin": body.Providers.TVDBPin, "omdb": body.Providers.OMDbAPIKey} {
		if got != "********" {
			t.Errorf("%s reads back as %q, want the mask", name, got)
		}
	}
	if body.Providers.TVDBAPIKey != "" {
		t.Errorf("an unset secret must read back empty, got %q", body.Providers.TVDBAPIKey)
	}
	if strings.Contains(recorder.Body.String(), "42abcdef") {
		t.Errorf("a clear-text secret reached the response: %s", recorder.Body.String())
	}
	for _, status := range body.ProvidersStatus {
		if (status.ID == "tvdb_pin" || status.ID == "tmdb") && !status.Configured {
			t.Errorf("%s has a stored value but reports configured=false", status.ID)
		}
	}
}

func stubProviderTest(t *testing.T, id string, verdict func(providerTestSecrets) (bool, string)) *providerTestSecrets {
	t.Helper()
	real, known := metadataProviderTests[id]
	if !known {
		t.Fatalf("no provider test registered for %q", id)
	}
	seen := &providerTestSecrets{}
	metadataProviderTests[id] = metadataProviderTest{
		stored: real.stored,
		validate: func(_ context.Context, secrets providerTestSecrets) (bool, string) {
			*seen = secrets
			return verdict(secrets)
		},
	}
	t.Cleanup(func() { metadataProviderTests[id] = real })
	return seen
}

func postProviderTest(t *testing.T, f *authzFixture, provider, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.do(t, http.MethodPost, "/api/settings/metadata/test/"+provider, body, f.adminToken, false)
}

func decodeProviderTest(t *testing.T, recorder *httptest.ResponseRecorder) (bool, string) {
	t.Helper()
	var body struct {
		Valid   bool   `json:"valid"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return body.Valid, body.Message
}

func TestProviderTestUsesTheDefaultKeyWhenNoneIsStored(t *testing.T) {
	f := metadataProbeFixture(t)
	withDefaultProviderKeys(t, models.MetadataProviderKeys{TMDBAPIKey: "shared-tmdb-secret"})
	seen := stubProviderTest(t, "tmdb", func(providerTestSecrets) (bool, string) {
		return searchVerdict(1, nil, validMessage("API key is", 1))
	})
	recorder := postProviderTest(t, f, "tmdb", `{}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("test answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if seen.key != "shared-tmdb-secret" {
		t.Errorf("provider received key %q, want the default", seen.key)
	}
	if strings.Contains(recorder.Body.String(), "shared-tmdb-secret") {
		t.Errorf("the default key reached the response: %s", recorder.Body.String())
	}
}

// Keys the admin never retypes still have to be testable, which the stored fallback buys
func TestProviderTestFallsBackToTheStoredKey(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"a typed key wins over the stored one", `{"api_key":"typed-key"}`, "typed-key"},
		{"the read mask tests the stored key", `{"api_key":"********"}`, "stored-key"},
		{"an empty field tests the stored key", `{"api_key":""}`, "stored-key"},
		{"an absent field tests the stored key", `{}`, "stored-key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := metadataProbeFixture(t)
			f.putMetadata(t, `{"providers":{"tmdb_api_key":"stored-key"}}`)
			seen := stubProviderTest(t, "tmdb", func(secrets providerTestSecrets) (bool, string) {
				return searchVerdict(1, nil, validMessage("API key is", 1))
			})

			recorder := postProviderTest(t, f, "tmdb", tc.body)
			if recorder.Code != http.StatusOK {
				t.Fatalf("test answered %d: %s", recorder.Code, recorder.Body.String())
			}
			if seen.key != tc.want {
				t.Errorf("provider received key %q, want %q", seen.key, tc.want)
			}
			if valid, message := decodeProviderTest(t, recorder); !valid || message == "" {
				t.Errorf("valid=%v message=%q, want a passing verdict with wording", valid, message)
			}
		})
	}
}

// The web sends an empty PIN whenever one is stored, so only the stored value matches what a scan uses
func TestTVDBProviderTestSendsTheStoredPin(t *testing.T) {
	f := metadataProbeFixture(t)
	f.putMetadata(t, `{"providers":{"tvdb_api_key":"stored-key","tvdb_pin":"stored-pin"}}`)
	seen := stubProviderTest(t, "tvdb", func(secrets providerTestSecrets) (bool, string) {
		return searchVerdict(1, nil, validMessage(tvdbSubject(secrets), 1))
	})

	recorder := postProviderTest(t, f, "tvdb", `{"api_key":"********","pin":""}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("test answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if seen.key != "stored-key" || seen.pin != "stored-pin" {
		t.Fatalf("provider received key %q pin %q, want the stored pair", seen.key, seen.pin)
	}
	valid, message := decodeProviderTest(t, recorder)
	if !valid || !strings.Contains(message, "PIN") {
		t.Errorf("valid=%v message=%q, want the message to report the PIN", valid, message)
	}
}

func TestProviderTestWithoutAnySecretIsRefused(t *testing.T) {
	f := metadataProbeFixture(t)
	stubProviderTest(t, "tmdb", func(providerTestSecrets) (bool, string) {
		t.Error("the provider was called without a key")
		return false, ""
	})

	recorder := postProviderTest(t, f, "tmdb", `{"api_key":""}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("test answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "API key required") {
		t.Errorf("unexpected error body: %s", recorder.Body.String())
	}
}

func TestUnknownProviderTestIsNotFound(t *testing.T) {
	f := metadataProbeFixture(t)

	recorder := postProviderTest(t, f, "imdb", `{"api_key":"k"}`)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("unknown provider answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "Unknown metadata provider") {
		t.Errorf("the refusal should name the reason, got %q", recorder.Body.String())
	}
}

// Refused credentials are a verdict, so the settings page renders the reason instead of a request failure
func TestRefusedCredentialIsAVerdictNotAnError(t *testing.T) {
	for _, id := range []string{"tmdb", "tvdb", "omdb", "discogs", "audiodb", "fanarttv"} {
		t.Run(id, func(t *testing.T) {
			f := metadataProbeFixture(t)
			stubProviderTest(t, id, func(providerTestSecrets) (bool, string) {
				return searchVerdict(0, errors.New("HTTP 401: /search"), "")
			})

			recorder := postProviderTest(t, f, id, `{"api_key":"wrong-key"}`)
			if recorder.Code != http.StatusOK {
				t.Fatalf("a refused key answered %d: %s", recorder.Code, recorder.Body.String())
			}
			valid, message := decodeProviderTest(t, recorder)
			if valid || !strings.Contains(message, "401") {
				t.Errorf("valid=%v message=%q, want an invalid verdict naming the failure", valid, message)
			}
		})
	}
}

// The verdicts are the wording the settings page shows, so they are pinned here and not only through the stubs
func TestProviderVerdictWording(t *testing.T) {
	cases := []struct {
		name    string
		valid   bool
		message string
		got     func() (bool, string)
	}{
		{"a working key reports the result count", true, "API key is valid. Found 3 results for test search.",
			func() (bool, string) { return searchVerdict(3, nil, validMessage("API key is", 3)) }},
		{"a stored PIN is named in the verdict", true, "API key and PIN are valid. Found 1 results for test search.",
			func() (bool, string) {
				secrets := providerTestSecrets{key: "k", pin: "p"}
				return searchVerdict(1, nil, validMessage(tvdbSubject(secrets), 1))
			}},
		{"a key without a PIN says so", true, "API key is valid. Found 1 results for test search.",
			func() (bool, string) {
				return searchVerdict(1, nil, validMessage(tvdbSubject(providerTestSecrets{key: "k"}), 1))
			}},
		{"an empty result set is not a pass", false, "API key works but no results returned",
			func() (bool, string) { return searchVerdict(0, nil, validMessage("API key is", 0)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			valid, message := tc.got()
			if valid != tc.valid || message != tc.message {
				t.Errorf("verdict = %v, %q, want %v, %q", valid, message, tc.valid, tc.message)
			}
		})
	}
}

// The provider language belongs to the library, so one found in the stored blob is neither read back nor sent
func TestMetadataSettingsResponseCarriesNoProviderLanguage(t *testing.T) {
	f := newAuthzFixture(t)
	f.exec(`INSERT INTO app_settings (key, value, updated_at) VALUES ('metadata', $1, CURRENT_TIMESTAMP)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, []byte(`{"provider_language":"fr-FR","store_mode":"local"}`))
	f.server.metadataSettings = settingCache[models.MetadataSettings]{}
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM app_settings WHERE key = 'metadata'`) })

	recorder := f.do(t, http.MethodGet, "/api/settings/metadata", "", f.adminToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET metadata settings answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if value, ok := body["provider_language"]; ok {
		t.Errorf("response carries provider_language %v", value)
	}
	if got := f.server.currentMetadataSettings().ProviderLanguage; got != "" {
		t.Errorf("stored provider_language %q was read back", got)
	}
}

func TestMetadataSettingsForLibraryIDUsesLibraryLanguage(t *testing.T) {
	f := newAuthzFixture(t)
	libraryID := uuid.New()
	f.exec(`INSERT INTO libraries (id, name, library_type, language) VALUES ($1, 'lang-scratch', 'movie', 'de-DE')`, libraryID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID) })

	cases := []struct {
		name      string
		libraryID uuid.UUID
		want      string
	}{
		{"the library language reaches the providers", libraryID, "de-DE"},
		{"an unknown library falls back to the server-wide settings", uuid.New(), ""},
		{"the nil id falls back to the server-wide settings", uuid.Nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := f.server.metadataSettingsForLibraryID(tc.libraryID).ProviderLanguage; got != tc.want {
				t.Errorf("provider language %q, want %q", got, tc.want)
			}
		})
	}
}
