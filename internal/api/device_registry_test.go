// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the device registry and the name "Who's playing" puts on a stream

package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestDeviceStampIsThrottled(t *testing.T) {
	s := &Server{}
	const deviceID = "web:throttle"
	if !s.deviceSeenDue(deviceID) {
		t.Fatal("the first request must stamp the device")
	}
	if s.deviceSeenDue(deviceID) {
		t.Error("a second request within the interval must not write again")
	}
	if !s.deviceSeenDue("web:another") {
		t.Error("a different device must still be stamped")
	}
}

func TestDeviceTokenStampHasItsOwnBudget(t *testing.T) {
	s := &Server{}
	const tokenID = "9f1c0a2e"
	if !s.deviceSeenDue(deviceTokenSeenKey + tokenID) {
		t.Fatal("the first request on a device token must stamp its usage")
	}
	if s.deviceSeenDue(deviceTokenSeenKey + tokenID) {
		t.Error("a second request within the interval must not write again")
	}
	if !s.deviceSeenDue(tokenDevicePrefix + tokenID) {
		t.Error("the usage stamp must not swallow the registry stamp of the same device")
	}
}

type deviceFixture struct {
	server   *Server
	userID   uuid.UUID
	fileID   uuid.UUID
	deviceID string
	exec     func(query string, args ...any)
}

func newDeviceFixture(t *testing.T, deviceID string) *deviceFixture {
	t.Helper()
	db := dbtest.Open(t)
	gin.SetMode(gin.TestMode)

	server := &Server{db: db}
	server.serverSettings.set(models.ServerSettings{
		MinResumeSeconds:        60,
		WatchedThresholdPercent: 90,
	})

	userID, libraryID, mediaID, fileID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("fixture %q: %v", query, err)
		}
	}
	exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
		userID, "dev-"+userID.String(), userID.String()+"@example.test")
	exec(`INSERT INTO libraries (id, name, library_type) VALUES ($1, 'device-scratch', 'movie')`, libraryID)
	exec(`INSERT INTO library_permissions (library_id, user_id) VALUES ($1, $2)`, libraryID, userID)
	exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Device Title', 'movie')`,
		mediaID, libraryID)
	exec(`INSERT INTO media_files (id, media_id, file_path, duration_seconds) VALUES ($1, $2, $3, 3600)`,
		fileID, mediaID, "movies/device/scratch.mkv")
	exec(`
		INSERT INTO playback_state (user_id, media_file_id, device_id, current_time_seconds, watched,
			paused, last_played_at, updated_at)
		VALUES ($1, $2, $3, 600, FALSE, FALSE, NOW(), NOW())
	`, userID, fileID, deviceID)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM playback_state WHERE user_id = $1`, userID)
		_, _ = db.Exec(`DELETE FROM devices WHERE user_id = $1`, userID)
		_, _ = db.Exec(`DELETE FROM media WHERE id = $1`, mediaID)
		_, _ = db.Exec(`DELETE FROM libraries WHERE id = $1`, libraryID)
		_, _ = db.Exec(`DELETE FROM users WHERE id = $1`, userID)
	})

	return &deviceFixture{server: server, userID: userID, fileID: fileID, deviceID: deviceID, exec: exec}
}

func (f *deviceFixture) entry(t *testing.T) nowPlayingEntry {
	t.Helper()
	entries, err := f.server.nowPlayingEntries()
	if err != nil {
		t.Fatalf("collect now playing: %v", err)
	}
	for _, e := range entries {
		if e.MediaFileID == f.fileID.String() {
			return e
		}
	}
	t.Fatalf("the playing file is missing from %d entries", len(entries))
	return nowPlayingEntry{}
}

func TestNowPlayingNamesTheEpisodeOnce(t *testing.T) {
	f := newDeviceFixture(t, "episode-tv")
	if e := f.entry(t); e.SeasonNumber != nil || e.EpisodeNumber != nil || e.EpisodeTitle != nil {
		t.Fatalf("a film got an episode: %+v", e)
	}
	var mediaID string
	if err := f.server.db.QueryRow(`SELECT media_id FROM media_files WHERE id = $1`, f.fileID).Scan(&mediaID); err != nil {
		t.Fatal(err)
	}
	seriesID, seasonID := uuid.New(), uuid.New()
	f.exec(`INSERT INTO tv_series (id, media_id) VALUES ($1, $2)`, seriesID, mediaID)
	f.exec(`INSERT INTO tv_seasons (id, series_id, season_number) VALUES ($1, $2, 2)`, seasonID, seriesID)
	for number, title := range map[int]string{1: "Frohes Neues", 2: "Wer bin ich"} {
		f.exec(`INSERT INTO tv_episodes (id, season_id, episode_number, title, media_file_id) VALUES ($1, $2, $3, $4, $5)`,
			uuid.New(), seasonID, number, title, f.fileID)
	}
	entries, err := f.server.nowPlayingEntries()
	if err != nil {
		t.Fatal(err)
	}
	var rows []nowPlayingEntry
	for _, e := range entries {
		if e.MediaFileID == f.fileID.String() {
			rows = append(rows, e)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("one player on a file with two episodes made %d rows", len(rows))
	}
	e := rows[0]
	if e.SeasonNumber == nil || *e.SeasonNumber != 2 || e.EpisodeNumber == nil || *e.EpisodeNumber != 1 || e.EpisodeTitle == nil || *e.EpisodeTitle != "Frohes Neues" {
		t.Fatalf("the row does not name the first episode of the file: %+v", e)
	}
}

func TestNowPlayingNamesTheDevice(t *testing.T) {
	cases := []struct {
		name       string
		deviceID   string
		identity   deviceIdentity
		wantDevice string
		wantDetail string
		wantForm   string
	}{
		{
			name:     "a registered device plays under its name",
			deviceID: "web:" + uuid.NewString(),
			identity: deviceIdentity{Name: "Living room TV", Platform: "Android TV", FormFactor: formFactorTV,
				Model: "SHIELD Android TV", OSVersion: "14", AppVersion: "2.2.1"},
			wantDevice: "Living room TV",
			wantDetail: "SHIELD Android TV, Android TV 14, Matinee 2.2.1",
			wantForm:   formFactorTV,
		},
		{
			name:       "a phone that reported no name is named by its model",
			deviceID:   "web:" + uuid.NewString(),
			identity:   deviceIdentity{Platform: "iOS", FormFactor: formFactorPhone, Model: "iPhone15,3", OSVersion: "18.3"},
			wantDevice: "iPhone15,3",
			wantDetail: "iOS 18.3",
			wantForm:   formFactorPhone,
		},
		{
			name:       "a browser is named by what it runs",
			deviceID:   "web:" + uuid.NewString(),
			identity:   deviceIdentity{UserAgent: "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/141.0 Safari/537.36"},
			wantDevice: "Chrome on Windows",
			wantDetail: "",
			wantForm:   formFactorDesktop,
		},
		{
			name:       "an id with no registry row stays unnamed",
			deviceID:   "web:" + uuid.NewString(),
			wantDevice: "",
		},
		{
			name:       "a report that carried no device id stays unnamed",
			deviceID:   "",
			wantDevice: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeviceFixture(t, tc.deviceID)
			if tc.identity != (deviceIdentity{}) {
				if err := f.server.upsertDevice(tc.deviceID, f.userID, tc.identity); err != nil {
					t.Fatalf("register device: %v", err)
				}
			}

			entry := f.entry(t)
			if entry.Device != tc.wantDevice {
				t.Errorf("device = %q, want %q", entry.Device, tc.wantDevice)
			}
			if entry.DeviceDetail != tc.wantDetail {
				t.Errorf("detail = %q, want %q", entry.DeviceDetail, tc.wantDetail)
			}
			if entry.DeviceForm != tc.wantForm {
				t.Errorf("form factor = %q, want %q", entry.DeviceForm, tc.wantForm)
			}
			if entry.DeviceID != tc.deviceID {
				t.Errorf("device id = %q, want %q", entry.DeviceID, tc.deviceID)
			}
		})
	}
}

// Browser sessions write under the app's id and report nothing, so an empty field must never wipe a stored one
func TestDeviceRegistryKeepsWhatAnAppReported(t *testing.T) {
	f := newDeviceFixture(t, "web:"+uuid.NewString())
	app := deviceIdentity{Name: "Anna's phone", Platform: "iOS", FormFactor: formFactorPhone,
		Model: "iPhone15,3", OSVersion: "18.2", AppVersion: "2.2.1"}
	if err := f.server.upsertDevice(f.deviceID, f.userID, app); err != nil {
		t.Fatalf("register device: %v", err)
	}
	if err := f.server.upsertDevice(f.deviceID, f.userID, deviceIdentity{Platform: "iOS"}); err != nil {
		t.Fatalf("re-register device: %v", err)
	}

	entry := f.entry(t)
	if entry.Device != "Anna's phone" {
		t.Errorf("device = %q, want the stored name", entry.Device)
	}
	if entry.DeviceDetail != "iPhone15,3, iOS 18.2, Matinee 2.2.1" {
		t.Errorf("detail = %q, want the stored model, system and app version", entry.DeviceDetail)
	}

	if err := f.server.upsertDevice(f.deviceID, f.userID, deviceIdentity{OSVersion: "18.3"}); err != nil {
		t.Fatalf("update the system version: %v", err)
	}
	if entry := f.entry(t); entry.DeviceDetail != "iPhone15,3, iOS 18.3, Matinee 2.2.1" {
		t.Errorf("detail = %q, want the newer system version", entry.DeviceDetail)
	}
}

// Browsers never pair and write no device token, so the registry alone says when a device was last here
func TestDeviceRegistryStampsWhenItWasLastSeen(t *testing.T) {
	f := newDeviceFixture(t, "web:"+uuid.NewString())
	if err := f.server.upsertDevice(f.deviceID, f.userID, deviceIdentity{Name: "Desk"}); err != nil {
		t.Fatalf("register device: %v", err)
	}
	var first time.Time
	if err := f.server.db.QueryRow(`SELECT last_seen_at FROM devices WHERE device_id = $1`, f.deviceID).Scan(&first); err != nil {
		t.Fatalf("read the stamp: %v", err)
	}
	if first.IsZero() {
		t.Fatal("a registered device carries no last seen stamp")
	}
}

// Heartbeats rewrite updated_at in arbitrary order, so a recency sort would reshuffle rows on every push
func TestNowPlayingIsOrderedByUserName(t *testing.T) {
	f := newDeviceFixture(t, "web:"+uuid.NewString())
	names := []string{"zoe-" + uuid.NewString(), "adam-" + uuid.NewString(), "mia-" + uuid.NewString()}
	for i, name := range names {
		userID := uuid.New()
		f.exec(`INSERT INTO users (id, username, email, password_hash) VALUES ($1, $2, $3, 'x')`,
			userID, name, userID.String()+"@example.test")
		f.exec(`INSERT INTO library_permissions (library_id, user_id) SELECT library_id, $2 FROM library_permissions WHERE user_id = $1`,
			f.userID, userID)
		f.exec(fmt.Sprintf(`
			INSERT INTO playback_state (user_id, media_file_id, device_id, current_time_seconds, watched,
				paused, last_played_at, updated_at)
			VALUES ($1, $2, $3, 600, FALSE, FALSE, NOW(), NOW() - INTERVAL '%d seconds')
		`, 20-8*i), userID, f.fileID, "web:"+uuid.NewString())
		t.Cleanup(func() {
			_, _ = f.server.db.Exec(`DELETE FROM playback_state WHERE user_id = $1`, userID)
			_, _ = f.server.db.Exec(`DELETE FROM library_permissions WHERE user_id = $1`, userID)
			_, _ = f.server.db.Exec(`DELETE FROM users WHERE id = $1`, userID)
		})
	}

	entries, err := f.server.nowPlayingEntries()
	if err != nil {
		t.Fatalf("collect now playing: %v", err)
	}
	var got []string
	for _, e := range entries {
		for _, name := range names {
			if e.Username == name {
				got = append(got, name)
			}
		}
	}
	want := []string{names[1], names[2], names[0]}
	if len(got) != len(want) {
		t.Fatalf("got %d of the seeded users in the list, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// PostgreSQL refuses a value that ends inside a character or holds a zero byte
func TestTrimmedDeviceFieldsStayValidText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		limit int
		want  string
	}{
		{"short text stays", "  Wohnzimmer  ", 16, "Wohnzimmer"},
		{"a cut inside a character drops it", "Küche", 2, "K"},
		{"a cut between characters keeps them", "Küche", 3, "Kü"},
		{"wide characters", strings.Repeat("居", 100), 200, strings.Repeat("居", 66)},
		{"a space left at the cut goes too", "TV im Keller", 3, "TV"},
		{"bytes that are no text", "TV\xff\xfe", 16, "TV"},
		{"a zero byte", "T\x00V", 16, "TV"},
	} {
		if got := trimTo(tc.value, tc.limit); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
