// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package config loads the server configuration from environment variables
package config

import (
	"errors"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	DatabaseURL                string
	Port                       string
	JWTSecret                  string
	MediaPath                  string
	CORSOrigins                []string
	Debug                      bool
	MetadataCachePath          string
	HLSCachePath               string
	SegmentDuration            float64
	BrandingPath               string
	PluginsPath                string
	DownloadCacheMaxGB         float64
	DownloadMaxConcurrent      int
	DownloadAudioMaxConcurrent int
	SessionIdleTimeoutMin      int
	TranscodeMaxJobs           int
	TranscodeFFmpegThreads     int
	TranscodeMaxLiveWriters    int
	TranscodeAheadHigh         int
	TranscodeAheadLow          int
	TranscodeSeekThreshold     int
	TranscodeHWProbe           bool
	HLSCacheMaxGB              float64
	TrickplayCacheMaxGB        float64
	TranscodeLiveRemux         bool
	TranscodeHLSAudioCopy      bool
	IntroDetectWorkers         int
	JobWorkers                 int
	TrustedProxies             []string
}

// Placeholders from the shipped configuration files, which would otherwise run as a publicly known secret
var insecureSecrets = map[string]bool{
	"change-me":                                     true,
	"change-me-in-production":                       true,
	"change-me-openssl-rand-hex-32":                 true,
	"dev-only-secret-change-me-please-32bytes":      true,
	"matinee-fallback-secret-please-set-JWT_SECRET": true,
}

func Load() (*Config, error) {
	secret := getEnv("JWT_SECRET", "")
	if len(secret) < 32 || strings.TrimSpace(secret) != secret || insecureSecrets[secret] {
		return nil, errors.New("JWT_SECRET must contain at least 32 bytes, without surrounding whitespace or a placeholder value. Generate one with openssl rand -hex 32")
	}

	return &Config{
		DatabaseURL:                getEnv("DATABASE_URL", ""),
		Port:                       getEnv("PORT", "8080"),
		JWTSecret:                  secret,
		MediaPath:                  getEnv("MEDIA_PATH", "/media"),
		CORSOrigins:                parseCORSOrigins(getEnv("CORS_ORIGIN", "http://localhost:3000")),
		Debug:                      getEnvAsBool("DEBUG", false),
		MetadataCachePath:          getEnv("METADATA_CACHE_PATH", "/var/lib/matinee/metadata-cache"),
		HLSCachePath:               getEnv("HLS_CACHE_PATH", "/tmp/matinee-hls"),
		SegmentDuration:            getEnvAsFloat("SEGMENT_DURATION", 4),
		BrandingPath:               getEnv("BRANDING_PATH", "/data/branding"),
		PluginsPath:                getEnv("PLUGINS_PATH", "/data/plugins"),
		DownloadCacheMaxGB:         getEnvAsFloat("DOWNLOAD_CACHE_MAX_GB", 20),
		DownloadMaxConcurrent:      clampInt(getEnvAsInt("DOWNLOAD_MAX_CONCURRENT", 1), 1, 8),
		DownloadAudioMaxConcurrent: clampInt(getEnvAsInt("DOWNLOAD_AUDIO_MAX_CONCURRENT", 2), 1, 8),
		SessionIdleTimeoutMin:      clampInt(getEnvAsInt("SESSION_IDLE_TIMEOUT_MIN", 30), 1, 24*60),
		TranscodeMaxJobs:           clampInt(getEnvAsInt("TRANSCODE_MAX_JOBS", 0), 0, 64),
		TranscodeFFmpegThreads:     clampInt(getEnvAsInt("FFMPEG_THREADS", 0), 0, 64),
		TranscodeMaxLiveWriters:    clampInt(getEnvAsInt("TRANSCODE_MAX_LIVE_WRITERS", 0), 0, 256),
		TranscodeHWProbe:           !strings.EqualFold(strings.TrimSpace(os.Getenv("TRANSCODE_HW_PROBE")), "off"),
		TranscodeAheadHigh:         clampInt(getEnvAsInt("TRANSCODE_AHEAD_HIGH", 0), 0, 256),
		TranscodeAheadLow:          clampInt(getEnvAsInt("TRANSCODE_AHEAD_LOW", 0), 0, 256),
		TranscodeSeekThreshold:     clampInt(getEnvAsInt("TRANSCODE_SEEK_THRESHOLD", 0), 0, 512),
		HLSCacheMaxGB:              getEnvAsFloat("HLS_CACHE_MAX_GB", 10),
		TrickplayCacheMaxGB:        getEnvAsFloat("TRICKPLAY_CACHE_MAX_GB", 50),
		TranscodeLiveRemux:         getEnvAsBool("TRANSCODE_LIVE_REMUX", false),
		TranscodeHLSAudioCopy:      getEnvAsBool("TRANSCODE_HLS_AUDIO_COPY", true),
		IntroDetectWorkers:         clampInt(getEnvAsInt("INTRODETECT_WORKERS", 2), 1, 8),
		JobWorkers:                 clampInt(getEnvAsInt("JOB_WORKERS", 3), 1, 8),
		TrustedProxies:             parseTrustedProxies(getEnv("TRUSTED_PROXIES", "127.0.0.1,::1")),
	}, nil
}

// Nil allows every origin, which an empty value or a "*" anywhere in the list asks for
func parseCORSOrigins(raw string) []string {
	var origins []string
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimRight(strings.TrimSpace(entry), "/")
		if entry == "*" {
			return nil
		}
		if entry != "" {
			origins = append(origins, entry)
		}
	}
	return origins
}

// Keeps only IP addresses and CIDR blocks, since a typo must not widen who may name the client to the rate limiter
func parseTrustedProxies(raw string) []string {
	var proxies []string
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(entry); err != nil && net.ParseIP(entry) == nil {
			log.Printf("WARNING: TRUSTED_PROXIES entry %q is neither an IP address nor a CIDR block, so it is ignored.", entry)
			continue
		}
		proxies = append(proxies, entry)
	}
	return proxies
}

func getEnvAsInt(key string, defaultValue int) int {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.Atoi(value); err == nil {
			return parsed
		}
	}
	return defaultValue
}

func clampInt(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func getEnvAsFloat(key string, defaultValue float64) float64 {
	if value := os.Getenv(key); value != "" {
		if parsed, err := strconv.ParseFloat(value, 64); err == nil && parsed > 0 {
			return parsed
		}
	}
	return defaultValue
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvAsBool(key string, defaultValue bool) bool {
	val := os.Getenv(key)
	if val == "" {
		return defaultValue
	}
	if parsed, err := strconv.ParseBool(val); err == nil {
		return parsed
	}
	switch strings.ToLower(val) {
	case "on", "yes", "y":
		return true
	case "off", "no", "n":
		return false
	default:
		return defaultValue
	}
}
