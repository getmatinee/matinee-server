// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Settings writes, where a field left out keeps its stored value and only an empty one clears it

package api

import (
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

// Settings tabs PUT only the fields they own, so a field left out keeps its value and only an empty one clears it
func TestSettingsPatchKeepsLeftOutFieldsAndClearsEmptyOnes(t *testing.T) {
	current := models.ServerSettings{
		AllowSelfRegistration:     true,
		RequireRegistrationSecret: true,
		Debug:                     true,
		ProblemBannerHidden:       true,
		MaxConcurrentStreams:      4,
		MaxPauseMinutesVideo:      30,
		DefaultLibraryIDs:         []string{"lib-1"},
		DefaultTheme:              "classic",
		Timezone:                  "Europe/Zurich",
		MinResumeSeconds:          60,
		PublicWebURL:              "https://watch.example.test",
	}
	cases := []struct {
		name  string
		body  string
		check func(models.ServerSettings) bool
	}{
		{"a flag left out keeps its value", `{"default_theme":"dark"}`, func(got models.ServerSettings) bool {
			return got.AllowSelfRegistration && got.RequireRegistrationSecret && got.Debug && got.ProblemBannerHidden && got.DefaultTheme == "dark"
		}},
		{"a number left out keeps its value", `{}`, func(got models.ServerSettings) bool {
			return got.MaxConcurrentStreams == 4 && got.MaxPauseMinutesVideo == 30 && got.MinResumeSeconds == 60
		}},
		{"a text left out keeps its value", `{"debug":true}`, func(got models.ServerSettings) bool {
			return got.PublicWebURL == "https://watch.example.test" && got.Timezone == "Europe/Zurich"
		}},
		{"an empty text clears the field", `{"public_web_url":"","timezone":""}`, func(got models.ServerSettings) bool {
			return got.PublicWebURL == "" && got.Timezone == ""
		}},
		{"an explicit false is a real edit", `{"allow_self_registration":false,"debug":false,"problem_banner_hidden":false}`, func(got models.ServerSettings) bool {
			return !got.AllowSelfRegistration && !got.Debug && !got.ProblemBannerHidden && got.RequireRegistrationSecret
		}},
		{"an explicit zero is a real edit", `{"max_concurrent_streams":0,"min_resume_seconds":0}`, func(got models.ServerSettings) bool {
			return got.MaxConcurrentStreams == 0 && got.MinResumeSeconds == 0 && got.MaxPauseMinutesVideo == 30
		}},
		{"an empty list clears the default libraries", `{"default_library_ids":[]}`, func(got models.ServerSettings) bool {
			return len(got.DefaultLibraryIDs) == 0
		}},
	}
	for _, tc := range cases {
		got, err := patchSetting(current, []byte(tc.body))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !tc.check(got) {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
	if _, err := patchSetting(current, []byte(`{"max_concurrent_streams":"four"}`)); err == nil {
		t.Error("a value of the wrong type was accepted")
	}
}

// The cached settings hand their slices to every reader, so patching a copy must not write into them
func TestSettingsPatchLeavesTheStoredValueAlone(t *testing.T) {
	current := models.ServerSettings{DefaultLibraryIDs: []string{"lib-1", "lib-2"}}
	if _, err := patchSetting(current, []byte(`{"default_library_ids":["lib-3"]}`)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(current.DefaultLibraryIDs, []string{"lib-1", "lib-2"}) {
		t.Errorf("patching rewrote the stored list to %v", current.DefaultLibraryIDs)
	}
}

func TestSettingsPutCannotMoveTheBrandLogo(t *testing.T) {
	f := newAuthzFixture(t)
	settings := f.server.currentServerSettings()
	settings.BrandLogoPath = "logo.png"
	if err := f.server.persistServerSettings(settings); err != nil {
		t.Fatal(err)
	}
	if code := f.do(t, http.MethodPut, "/api/settings/server", `{"brand_logo_path":"/etc/passwd"}`, f.adminToken, false).Code; code != http.StatusOK {
		t.Fatalf("server settings answered %d", code)
	}
	if got := f.server.currentServerSettings().BrandLogoPath; got != "logo.png" {
		t.Errorf("brand logo path = %q, want the stored one", got)
	}
}

func TestScannerPutKeepsWhatTheCardDoesNotShow(t *testing.T) {
	f := newAuthzFixture(t)
	on := true
	if err := scannerSettingsBlob.put(f.db, &f.server.scannerSettings, models.ScannerSettings{AutoScan: &on, AutoScanIntervalHours: 24, MissingRetentionDays: 7}); err != nil {
		t.Fatal(err)
	}
	if code := f.do(t, http.MethodPut, "/api/settings/scanner", `{"auto_scan_interval_hours":6}`, f.adminToken, false).Code; code != http.StatusOK {
		t.Fatalf("scanner settings answered %d", code)
	}
	if got := f.server.currentScannerSettings(); got.MissingRetentionDays != 7 || !got.AutoScanEnabled() || got.AutoScanIntervalHours != 6 {
		t.Errorf("changing the interval changed another setting: %+v", got)
	}
	if code := f.do(t, http.MethodPut, "/api/settings/scanner", `{"missing_retention_days":0}`, f.adminToken, false).Code; code != http.StatusOK {
		t.Fatalf("scanner settings answered %d", code)
	}
	if got := f.server.currentScannerSettings(); got.MissingRetentionDays != 0 || got.AutoScanIntervalHours != 6 {
		t.Errorf("keeping missing entries forever was not stored: %+v", got)
	}
}

// Switches an install never stored read as on, false turns one off, and null resets it to on
func TestScannerSwitchesReadNilAsOn(t *testing.T) {
	f := newAuthzFixture(t)
	if got := f.server.currentScannerSettings(); !got.AutoScanEnabled() || !got.ChangeDetectionEnabled() || got.ChangeDetectionPollMinutes != 5 {
		t.Errorf("an install without a stored row reads %+v, want both switches on and a 5 minute poll", got)
	}
	if _, err := f.db.Exec(`INSERT INTO app_settings (key, value) VALUES ('scanner', '{"missing_retention_days":7}')`); err != nil {
		t.Fatal(err)
	}
	f.server.scannerSettings = settingCache[models.ScannerSettings]{}
	if got := f.server.currentScannerSettings(); !got.AutoScanEnabled() || !got.ChangeDetectionEnabled() {
		t.Errorf("a stored row without the keys reads %+v, want both switches on", got)
	}
	steps := []struct {
		body        string
		autoScan    bool
		changes     bool
		pollMinutes int
	}{
		{`{"change_detection_enabled":false}`, true, false, 5},
		{`{"auto_scan_enabled":false}`, false, false, 5},
		{`{"auto_scan_enabled":null,"change_detection_enabled":null}`, true, true, 5},
		{`{"change_detection_poll_minutes":1}`, true, true, 2},
		{`{"change_detection_poll_minutes":999}`, true, true, 60},
		{`{"change_detection_poll_minutes":0}`, true, true, 5},
	}
	for _, step := range steps {
		if code := f.do(t, http.MethodPut, "/api/settings/scanner", step.body, f.adminToken, false).Code; code != http.StatusOK {
			t.Fatalf("%s answered %d", step.body, code)
		}
		got := f.server.currentScannerSettings()
		if got.AutoScanEnabled() != step.autoScan || got.ChangeDetectionEnabled() != step.changes || got.ChangeDetectionPollMinutes != step.pollMinutes {
			t.Errorf("after %s the settings read %+v", step.body, got)
		}
	}
}

func TestMinResumeSecondsStaysWithinTenMinutes(t *testing.T) {
	cases := []struct {
		name string
		in   int
		want int
	}{
		{"zero resumes everything", 0, 0},
		{"a value inside the range is kept", 45, 45},
		{"negative becomes zero", -5, 0},
		{"more than ten minutes is capped", 3600, 600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeServerSettings(models.ServerSettings{MinResumeSeconds: tc.in}).MinResumeSeconds
			if got != tc.want {
				t.Errorf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCacheBudgetsFallBackWhenTheStoredBlobPredatesThem(t *testing.T) {
	cases := []struct {
		name  string
		value float64
		want  float64
	}{
		{"absent from an older blob", 0, 10},
		{"a negative value", -5, 10},
		{"too small to hold one film", 0.2, 10},
		{"a real setting", 40, 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampCacheGB(tc.value, 10); got != tc.want {
				t.Errorf("clampCacheGB(%v) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestHomeNetworkAnnouncementSettings(t *testing.T) {
	if !defaultServerSettings().LocalDiscoveryEnabled() {
		t.Error("a new server does not announce itself on the home network")
	}
	off := false
	if (models.ServerSettings{LocalDiscovery: &off}).LocalDiscoveryEnabled() {
		t.Error("the switch does not turn the announcement off")
	}
	cases := []struct {
		name, in, want string
	}{
		{"spaces collapse", "  Living   room ", "Living room"},
		{"dots would split the DNS label", "nas.home.arpa", "nas home arpa"},
		{"a label holds 63 bytes", strings.Repeat("ä", 40), strings.Repeat("ä", 31)},
	}
	for _, tc := range cases {
		if got := normalizeDiscoveryName(tc.in); got != tc.want {
			t.Errorf("%s: %q became %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	if got := discoveryName(models.ServerSettings{LocalDiscoveryName: "Cinema"}); got != "Cinema" {
		t.Errorf("the admin's name reads %q", got)
	}
	if got := discoveryName(models.ServerSettings{}); got == "" {
		t.Error("without a name the announcement has no name at all")
	}
}

func TestTheAnnouncementCarriesTheAddressThatWorksAwayFromHome(t *testing.T) {
	cases := []struct {
		name     string
		settings models.ServerSettings
		want     string
	}{
		{"the public API address loses the /api the apps add", models.ServerSettings{PublicAPIURL: "https://media.example.com/api", PublicWebURL: "https://web.example.com"}, "https://media.example.com"},
		{"a base path in front of /api stays", models.ServerSettings{PublicAPIURL: "https://example.com/matinee/api/"}, "https://example.com/matinee"},
		{"the public web address stands in", models.ServerSettings{PublicWebURL: "https://web.example.com/"}, "https://web.example.com"},
		{"a home server without a public address announces none", models.ServerSettings{}, ""},
		{"an address without a scheme is no address", models.ServerSettings{PublicAPIURL: "media.example.com"}, ""},
		{"an address longer than one TXT string is left out", models.ServerSettings{PublicAPIURL: "https://" + strings.Repeat("a", 250) + ".example.com"}, ""},
	}
	for _, tc := range cases {
		if got := discoveryURL(tc.settings); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Tests and local setups listen on loopback, which nothing on the home network can reach, so they never announce
func TestOnlyAReachableListenerAnnounces(t *testing.T) {
	s := &Server{}
	s.announceOn(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18096})
	if port := s.listenPort.Load(); port != 0 {
		t.Errorf("a loopback listener set port %d for the announcement", port)
	}
	s.announceOn(&net.TCPAddr{IP: net.IPv6unspecified, Port: 8080})
	if port := s.listenPort.Load(); port != 8080 {
		t.Errorf("a listener on every interface set port %d, want 8080", port)
	}
}

func TestTheInterfaceLanguageKeepsACatalogIDAndNothingElse(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"a catalog id stays", "de_DE", "de_DE"},
		{"a second region of one language stays apart", "de_CH", "de_CH"},
		{"a bare language stays for a client that names no region", "fr", "fr"},
		{"a browser tag is not a catalog id", "de-DE", defaultUILanguage},
		{"a lower case region is not a catalog id", "de_de", defaultUILanguage},
		{"empty falls to the default", "", defaultUILanguage},
		{"markup never reaches the column", "<b>de</b>", defaultUILanguage},
	}
	for _, tc := range cases {
		if got := normalizeUILanguage(tc.in); got != tc.want {
			t.Errorf("%s: normalizeUILanguage(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	if defaultServerSettings().DefaultLanguage != "en_US" {
		t.Errorf("a new server starts in %q, want en_US", defaultServerSettings().DefaultLanguage)
	}
}
