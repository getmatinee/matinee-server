// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin metadata settings with provider priority, secret masking, persistence and the provider credential test

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"strings"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/secret"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	"github.com/gin-gonic/gin"
)

// The placeholder every stored secret is read back as. Sending it back on a write keeps the stored value
const secretMask = "********"

// Optional providers run without a key, so Configured only says whether one is set. DefaultKey marks a provider running on the shared Matinee key
type metadataProviderStatus struct {
	ID          string `json:"id"`
	RequiresKey bool   `json:"requires_key"`
	Configured  bool   `json:"configured"`
	Optional    bool   `json:"optional,omitempty"`
	DefaultKey  bool   `json:"default_key,omitempty"`
}

type metadataSettingsResponse struct {
	models.MetadataSettings
	ProvidersStatus []metadataProviderStatus `json:"providers_status"`
}

func knownProviders() []string {
	return append(defaultProviderPriority(), "omdb", "audiodb", "fanarttv")
}

// The keys a provider can use but does not need. The TVDB PIN rides along under its own id
func optionalProviderKey(id string, keys models.MetadataProviderKeys) (string, bool) {
	switch id {
	case "audiodb":
		return keys.AudioDBAPIKey, true
	case "tvdb_pin":
		return keys.TVDBPin, true
	}
	return "", false
}

func metadataProvidersStatus(own, defaults models.MetadataProviderKeys) []metadataProviderStatus {
	keys, defaulted := metadata.EffectiveProviderKeys(own, defaults)
	defaulted["tvdb_pin"] = defaulted["tvdb"] && keys.TVDBPin != ""
	providers := append(knownProviders(), "tvdb_pin")
	status := make([]metadataProviderStatus, 0, len(providers))
	for _, id := range providers {
		entry := metadataProviderStatus{
			ID:          id,
			RequiresKey: metadata.ProviderRequiresKey(id),
			Configured:  metadata.ProviderConfigured(id, keys),
			DefaultKey:  defaulted[id],
		}
		if key, optional := optionalProviderKey(id, keys); optional {
			entry.Optional = true
			entry.Configured = strings.TrimSpace(key) != ""
		}
		status = append(status, entry)
	}
	return status
}

func (s *Server) getMetadataSettingsHandler(c *gin.Context) {
	own := s.storedMetadataSettings().Providers
	sanitized := s.currentMetadataSettings()
	eachProviderKey(&sanitized.Providers, own, func(_, stored string) string { return maskSecret(stored) })
	c.JSON(http.StatusOK, metadataSettingsResponse{MetadataSettings: sanitized, ProvidersStatus: metadataProvidersStatus(own, defaultProviderKeys())})
}

type metadataProviderWarning struct {
	Provider string `json:"provider"`
	Reason   string `json:"reason"`
}

func pruneUnconfiguredProviders(priority []string, keys models.MetadataProviderKeys) ([]string, []metadataProviderWarning) {
	var kept []string
	var warnings []metadataProviderWarning
	for _, provider := range priority {
		if provider == "fanarttv" {
			continue
		}
		if !metadata.ProviderConfigured(provider, keys) {
			warnings = append(warnings, metadataProviderWarning{Provider: provider, Reason: "api_key_missing"})
			continue
		}
		kept = append(kept, provider)
	}
	return kept, warnings
}

func effectiveProviderPriority(priority []string, keys models.MetadataProviderKeys) ([]string, []metadataProviderWarning) {
	kept, warnings := pruneUnconfiguredProviders(priority, keys)
	if len(kept) == 0 {
		kept = []string{"local"}
	}
	return kept, warnings
}

// Every field of the key set is a secret, so fn sees each one sent next to the one stored and returns what goes in its place
func eachProviderKey(keys *models.MetadataProviderKeys, stored models.MetadataProviderKeys, fn func(sent, stored string) string) {
	target, source := reflect.ValueOf(keys).Elem(), reflect.ValueOf(stored)
	for i := range target.NumField() {
		target.Field(i).SetString(fn(target.Field(i).String(), source.Field(i).String()))
	}
}

func (s *Server) updateMetadataSettingsHandler(c *gin.Context) {
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	existing := s.storedMetadataSettings()
	payload, err := patchSetting(existing, body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	// Secrets are read back as the mask, so a mask sent back keeps the stored key
	eachProviderKey(&payload.Providers, existing.Providers, func(sent, stored string) string {
		if sent == secretMask {
			return stored
		}
		return sent
	})
	if len(payload.ProviderPriority) == 0 {
		payload.ProviderPriority = defaultProviderPriority()
	}
	effective, _ := metadata.EffectiveProviderKeys(payload.Providers, defaultProviderKeys())
	pruned, warnings := effectiveProviderPriority(payload.ProviderPriority, effective)
	payload.ProviderPriority = pruned
	if err := s.persistMetadataSettings(payload); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not persist metadata settings"})
		return
	}

	response := gin.H{
		"message":           "Metadata settings updated",
		"provider_priority": payload.ProviderPriority,
	}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}
	if unwritable := s.probeMediaWrites(); len(unwritable) > 0 {
		response["unwritable_paths"] = unwritable
	}
	c.JSON(http.StatusOK, response)
}

// Tests swap in their own defaults here
var defaultProviderKeys = metadata.DefaultProviderKeys

// The admin's own keys sit sealed under JWT_SECRET in the row
func (s *Server) metadataSettingsBlob() appSetting[models.MetadataSettings] {
	return appSetting[models.MetadataSettings]{
		key:       "metadata",
		defaults:  defaultMetadataSettings,
		normalize: normalizeMetadataSettings,
		seal: func(settings models.MetadataSettings) (models.MetadataSettings, error) {
			var sealErr error
			eachProviderKey(&settings.Providers, settings.Providers, func(_, plain string) string {
				if plain == "" {
					return ""
				}
				sealed, err := secret.Seal(plain, s.config.JWTSecret)
				if err != nil && sealErr == nil {
					sealErr = err
				}
				return sealed
			})
			return settings, sealErr
		},
		open: func(settings models.MetadataSettings) models.MetadataSettings {
			eachProviderKey(&settings.Providers, settings.Providers, func(_, sealed string) string {
				if sealed == "" {
					return ""
				}
				plain, err := secret.Open(sealed, s.config.JWTSecret)
				if err != nil {
					log.Printf("metadata settings: a stored provider key does not open under the current JWT_SECRET and is ignored until it is entered again")
					return ""
				}
				return plain
			})
			return settings
		},
	}
}

func normalizeMetadataSettings(settings models.MetadataSettings) models.MetadataSettings {
	defaults := defaultMetadataSettings()
	if settings.StoreMode == "" {
		settings.StoreMode = defaults.StoreMode
	}
	if settings.RatingProvider == "" {
		settings.RatingProvider = defaults.RatingProvider
	}
	switch settings.MatchStrictness {
	case "strict", "normal", "lenient":
	default:
		settings.MatchStrictness = defaults.MatchStrictness
	}
	if strings.TrimSpace(settings.CertificationCountry) == "" {
		settings.CertificationCountry = defaults.CertificationCountry
	}
	return settings
}

func (s *Server) persistMetadataSettings(settings models.MetadataSettings) error {
	return s.metadataSettingsBlob().put(s.db, &s.metadataSettings, settings)
}

// Only the admin's own keys, so what the settings API masks or patches can never carry a default key
func (s *Server) storedMetadataSettings() models.MetadataSettings {
	return s.metadataSettingsBlob().get(s.db, &s.metadataSettings)
}

func (s *Server) onlineTrailers() bool {
	return settingsval.BoolDefault(s.storedMetadataSettings().OnlineTrailers, true)
}

// Empty keys fall back to the shared defaults, and providers still without a key drop out of the priority
func (s *Server) currentMetadataSettings() models.MetadataSettings {
	settings := s.storedMetadataSettings()
	settings.Providers, _ = metadata.EffectiveProviderKeys(settings.Providers, defaultProviderKeys())
	settings.ProviderPriority, _ = effectiveProviderPriority(settings.ProviderPriority, settings.Providers)
	return settings
}

func defaultProviderPriority() []string {
	return []string{"local", "tmdb", "tvdb", "audible", "storytel", "musicbrainz", "discogs"}
}

func defaultMetadataSettings() models.MetadataSettings {
	return models.MetadataSettings{
		ProviderPriority:     defaultProviderPriority(),
		StoreMode:            "cache",
		PreferLocal:          true,
		WriteNFO:             false,
		RatingProvider:       "imdb",
		MatchStrictness:      "normal",
		CertificationCountry: "DE",
		Providers:            models.MetadataProviderKeys{},
	}
}

func mergeMetadataSettings(base models.MetadataSettings, override *models.MetadataLibrarySettings) models.MetadataSettings {
	result := base
	if override != nil {
		if len(override.ProviderPriority) > 0 {
			result.ProviderPriority = override.ProviderPriority
		}
	}
	result.ProviderPriority, _ = effectiveProviderPriority(result.ProviderPriority, result.Providers)
	return result
}

func maskSecret(value string) string {
	if value == "" {
		return ""
	}
	return secretMask
}

// present is false when the field was left out, and a nil value with present set means the client sent null
type secretField struct {
	present bool
	value   *string
}

func (f *secretField) UnmarshalJSON(raw []byte) error {
	f.present = true
	f.value = nil
	if string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, &f.value)
}

func (f secretField) resolve(existing string) string {
	return resolveSecretField(f.present, f.value, existing)
}

func clearsSecret(present bool, submitted *string) bool {
	return present && submitted == nil
}

// Null clears the stored secret, an absent, empty or masked field keeps it, and anything else replaces it
func resolveSecretField(present bool, submitted *string, existing string) string {
	if !present {
		return existing
	}
	if submitted == nil {
		return ""
	}
	if *submitted == "" || *submitted == secretMask {
		return existing
	}
	return *submitted
}

// The credentials one provider test runs with. Only TheTVDB needs a second one
type providerTestSecrets struct {
	key string
	pin string
}

// Reading the stored secrets is separate from the call, so an omitted request field can fall back to what is saved
type metadataProviderTest struct {
	stored   func(models.MetadataProviderKeys) providerTestSecrets
	validate func(ctx context.Context, secrets providerTestSecrets) (bool, string)
}

// The subject brings its own verb, since the TVDB message has to name the PIN whenever one took part
func validMessage(subject string, count int) string {
	return fmt.Sprintf("%s valid. Found %d results for test search.", subject, count)
}

// Refused credentials are a failed test rather than a server fault, so the error travels in the message
func searchVerdict(count int, err error, message string) (bool, string) {
	if err != nil {
		return false, err.Error()
	}
	if count == 0 {
		return false, "API key works but no results returned"
	}
	return true, message
}

func tvdbSubject(secrets providerTestSecrets) string {
	if secrets.pin != "" {
		return "API key and PIN are"
	}
	return "API key is"
}

var metadataProviderTests = map[string]metadataProviderTest{
	"tmdb": {
		stored: func(keys models.MetadataProviderKeys) providerTestSecrets {
			return providerTestSecrets{key: keys.TMDBAPIKey}
		},
		validate: func(ctx context.Context, secrets providerTestSecrets) (bool, string) {
			results, err := metadata.NewTMDBProvider(secrets.key, "").WithContext(ctx).SearchMovie("The Matrix", nil)
			if err != nil && strings.Contains(err.Error(), "401") {
				return false, "The TMDB API key was rejected"
			}
			return searchVerdict(len(results), err, validMessage("API key is", len(results)))
		},
	},
	"tvdb": {
		stored: func(keys models.MetadataProviderKeys) providerTestSecrets {
			return providerTestSecrets{key: keys.TVDBAPIKey, pin: keys.TVDBPin}
		},
		validate: func(ctx context.Context, secrets providerTestSecrets) (bool, string) {
			results, err := metadata.NewTVDBProvider(secrets.key, secrets.pin, "").WithContext(ctx).SearchTV("Breaking Bad", nil)
			return searchVerdict(len(results), err, validMessage(tvdbSubject(secrets), len(results)))
		},
	},
	"omdb": {
		stored: func(keys models.MetadataProviderKeys) providerTestSecrets {
			return providerTestSecrets{key: keys.OMDbAPIKey}
		},
		validate: func(_ context.Context, secrets providerTestSecrets) (bool, string) {
			results, err := metadata.NewOMDbProvider(secrets.key).SearchMovie("The Matrix", nil)
			return searchVerdict(len(results), err, validMessage("API key is", len(results)))
		},
	},
	"discogs": {
		stored: func(keys models.MetadataProviderKeys) providerTestSecrets {
			return providerTestSecrets{key: keys.DiscogsToken}
		},
		validate: func(_ context.Context, secrets providerTestSecrets) (bool, string) {
			results, err := metadata.NewDiscogsProvider(secrets.key).SearchAlbum("Pink Floyd", "The Wall", nil)
			return searchVerdict(len(results), err, validMessage("Token is", len(results)))
		},
	},
	"audiodb": {
		stored: func(keys models.MetadataProviderKeys) providerTestSecrets {
			return providerTestSecrets{key: keys.AudioDBAPIKey}
		},
		validate: func(_ context.Context, secrets providerTestSecrets) (bool, string) {
			results, err := metadata.NewAudioDBProvider(secrets.key, "en").SearchAlbum("Pink Floyd", "The Wall", nil)
			return searchVerdict(len(results), err, validMessage("API key is", len(results)))
		},
	},
	"fanarttv": {
		stored: func(keys models.MetadataProviderKeys) providerTestSecrets {
			return providerTestSecrets{key: keys.FanartTVAPIKey}
		},
		validate: func(ctx context.Context, secrets providerTestSecrets) (bool, string) {
			if err := metadata.NewFanartTVProvider(secrets.key).ValidateKey(ctx); err != nil {
				return false, err.Error()
			}
			return true, "API key is valid."
		},
	},
}

func (s *Server) testMetadataProvider(c *gin.Context) {
	test, known := metadataProviderTests[c.Param("provider")]
	if !known {
		c.JSON(http.StatusNotFound, gin.H{"error": "Unknown metadata provider"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<16))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}
	var sent struct {
		APIKey secretField `json:"api_key"`
		Pin    secretField `json:"pin"`
	}
	if len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &sent) != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return
	}

	stored := test.stored(s.currentMetadataSettings().Providers)
	secrets := providerTestSecrets{
		key: strings.TrimSpace(sent.APIKey.resolve(stored.key)),
		pin: strings.TrimSpace(sent.Pin.resolve(stored.pin)),
	}
	if secrets.key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "API key required"})
		return
	}

	valid, message := test.validate(c.Request.Context(), secrets)
	c.JSON(http.StatusOK, gin.H{"valid": valid, "message": message})
}
