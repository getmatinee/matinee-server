// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the environment readers, whose parsing decides what a misspelt or out-of-range value turns into

package config

import (
	"bytes"
	"log"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestGetEnvAsInt(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  int
	}{
		{"unset keeps the default", "", 7},
		{"a number is read", "12", 12},
		{"a negative number is read as it stands", "-3", -3},
		{"garbage keeps the default", "twelve", 7},
		{"a float keeps the default", "1.5", 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MATINEE_TEST_INT", tc.value)
			if got := getEnvAsInt("MATINEE_TEST_INT", 7); got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGetEnvAsFloatDiscardsZeroAndBelow(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  float64
	}{
		{"unset keeps the default", "", 4},
		{"a positive value is read", "2.5", 2.5},
		{"an integer is read", "3", 3},
		{"zero keeps the default", "0", 4},
		{"a negative value keeps the default", "-1.5", 4},
		{"garbage keeps the default", "fast", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MATINEE_TEST_FLOAT", tc.value)
			if got := getEnvAsFloat("MATINEE_TEST_FLOAT", 4); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetEnvAsBool(t *testing.T) {
	cases := []struct {
		name  string
		value string
		def   bool
		want  bool
	}{
		{"unset keeps a false default", "", false, false},
		{"unset keeps a true default", "", true, true},
		{"true", "true", false, true},
		{"1", "1", false, true},
		{"on", "on", false, true},
		{"yes", "yes", false, true},
		{"y", "y", false, true},
		{"YES in upper case", "YES", false, true},
		{"false", "false", true, false},
		{"0", "0", true, false},
		{"off", "off", true, false},
		{"no", "no", true, false},
		{"n", "n", true, false},
		{"garbage keeps a false default", "maybe", false, false},
		{"garbage keeps a true default", "maybe", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MATINEE_TEST_BOOL", tc.value)
			if got := getEnvAsBool("MATINEE_TEST_BOOL", tc.def); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClampInt(t *testing.T) {
	cases := []struct {
		name        string
		v, min, max int
		want        int
	}{
		{"below the floor", -5, 1, 8, 1},
		{"at the floor", 1, 1, 8, 1},
		{"inside", 3, 1, 8, 3},
		{"at the ceiling", 8, 1, 8, 8},
		{"above the ceiling", 40, 1, 8, 8},
		{"a zero floor keeps zero", 0, 0, 64, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampInt(tc.v, tc.min, tc.max); got != tc.want {
				t.Errorf("clampInt(%d, %d, %d) = %d, want %d", tc.v, tc.min, tc.max, got, tc.want)
			}
		})
	}
}

// What survives decides whose X-Forwarded-For gin believes, and so the key every credential rate limiter counts on
func TestParseTrustedProxiesKeepsOnlyAddresses(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"the loopback default", "127.0.0.1,::1", []string{"127.0.0.1", "::1"}},
		{"a CIDR block", "10.0.0.0/8", []string{"10.0.0.0/8"}},
		{"surrounding space is trimmed", " 127.0.0.1 , 10.0.0.0/8 ", []string{"127.0.0.1", "10.0.0.0/8"}},
		{"empty entries are dropped", "127.0.0.1,,", []string{"127.0.0.1"}},
		{"a host name is not an address", "proxy.example.test", nil},
		{"a port is not part of an address", "127.0.0.1:8080", nil},
		{"a wildcard trusts nobody rather than everybody", "*", nil},
		{"one bad entry does not drop the good ones", "127.0.0.1,proxy.example.test,10.89.0.0/24", []string{"127.0.0.1", "10.89.0.0/24"}},
		{"an unset value trusts nobody", "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTrustedProxies(tc.raw)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestLoadTrustsOnlyLoopbackByDefault(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "")
	t.Setenv("JWT_SECRET", "config-test-secret-with-at-least-32-bytes")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.TrustedProxies
	if len(got) != 2 || got[0] != "127.0.0.1" || got[1] != "::1" {
		t.Errorf("default trusted proxies = %v, want the loopback addresses only", got)
	}
}

func TestLoadRejectsMissingWeakAndPlaceholderSecrets(t *testing.T) {
	for _, secret := range []string{"", "short", strings.Repeat(" ", 32), "change-me", "change-me-in-production", "change-me-openssl-rand-hex-32", "dev-only-secret-change-me-please-32bytes", "matinee-fallback-secret-please-set-JWT_SECRET", " " + strings.Repeat("x", 64), strings.Repeat("x", 64) + "\n"} {
		t.Run(secret, func(t *testing.T) {
			t.Setenv("JWT_SECRET", secret)
			cfg, err := Load()
			if err == nil || cfg != nil {
				t.Fatal("insecure configuration was accepted")
			}
			if !strings.Contains(err.Error(), "JWT_SECRET") || !strings.Contains(err.Error(), "openssl rand -hex 32") {
				t.Fatalf("missing setup instruction: %v", err)
			}
			if len(secret) > 16 && strings.TrimSpace(secret) != "" && strings.Contains(err.Error(), secret) {
				t.Fatal("configuration error reveals the secret")
			}
		})
	}
}

func TestLoadKeepsTheConfiguredSecret(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	t.Setenv("JWT_SECRET", secret)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret != secret {
		t.Fatal("configured secret changed")
	}
}

func TestCORSOriginsKeepTheListOrNameEveryOrigin(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  []string
	}{
		{"unset allows every origin", "", nil},
		{"a star allows every origin", "*", nil},
		{"a star anywhere in the list allows every origin", "https://films.example, *", nil},
		{"the list keeps its order", " https://films.example/ ,https://tv.example", []string{"https://films.example", "https://tv.example"}},
		{"empty entries are dropped", "https://films.example,,", []string{"https://films.example"}},
	}
	for _, tc := range cases {
		if got := parseCORSOrigins(tc.value); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The transcoder takes these slot counts as they are, so a zero or a huge value must never get past Load
func TestLoadKeepsDownloadSlotsBetweenOneAndEight(t *testing.T) {
	cases := []struct {
		name         string
		video, audio string
		wantVideo    int
		wantAudio    int
	}{
		{"unset takes the defaults", "", "", 1, 2},
		{"out of range is clamped", "99", "-1", 8, 1},
		{"zero is clamped to one slot", "0", "0", 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("JWT_SECRET", "config-test-secret-with-at-least-32-bytes")
			t.Setenv("DOWNLOAD_MAX_CONCURRENT", tc.video)
			t.Setenv("DOWNLOAD_AUDIO_MAX_CONCURRENT", tc.audio)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DownloadMaxConcurrent != tc.wantVideo || cfg.DownloadAudioMaxConcurrent != tc.wantAudio {
				t.Errorf("slots = %d video, %d audio, want %d and %d", cfg.DownloadMaxConcurrent, cfg.DownloadAudioMaxConcurrent, tc.wantVideo, tc.wantAudio)
			}
		})
	}
}

func TestEnvironmentValuesAreTrimmedAndUnknownOnesReported(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	t.Setenv("JWT_SECRET", strings.Repeat("s", 40))
	t.Setenv("MEDIA_PATH", "/srv/media \r")
	t.Setenv("JOB_WORKERS", " 5 ")
	t.Setenv("HLS_CACHE_MAX_GB", "25\r")
	t.Setenv("DEBUG", "Yes ")
	t.Setenv("TRANSCODE_HW_PROBE", "false")
	t.Setenv("TRANSCODE_LIVE_REMUX", "maybe")
	t.Setenv("FFMPEG_THREADS", "four")
	t.Setenv("DOWNLOAD_CACHE_MAX_GB", "0")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MediaPath != "/srv/media" || cfg.JobWorkers != 5 || cfg.HLSCacheMaxGB != 25 || !cfg.Debug {
		t.Errorf("values with a space behind them were read as %q, %d, %v, %v", cfg.MediaPath, cfg.JobWorkers, cfg.HLSCacheMaxGB, cfg.Debug)
	}
	if cfg.TranscodeHWProbe {
		t.Error("TRANSCODE_HW_PROBE=false left the probe on")
	}
	if cfg.TranscodeLiveRemux || cfg.TranscodeFFmpegThreads != 0 || cfg.DownloadCacheMaxGB != 20 {
		t.Error("an unknown value did not leave the default")
	}
	for _, name := range []string{"TRANSCODE_LIVE_REMUX", "FFMPEG_THREADS", "DOWNLOAD_CACHE_MAX_GB"} {
		if !strings.Contains(logged.String(), name) {
			t.Errorf("nothing in the log says that the value of %s is ignored", name)
		}
	}
	for _, name := range []string{"JOB_WORKERS", "DEBUG", "TRANSCODE_HW_PROBE", "JWT_SECRET"} {
		if strings.Contains(logged.String(), name) {
			t.Errorf("a usable value of %s was reported", name)
		}
	}
}
