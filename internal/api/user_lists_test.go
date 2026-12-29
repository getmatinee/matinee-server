// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the cover candidates, item counts and sharing rules of user lists under library grants and kids mode

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// Empty posters leave the column NULL and negative ages leave the rating unknown
func (f *authzFixture) seedPosterMedia(t *testing.T, libraryID uuid.UUID, mediaType, poster string, certAge int) uuid.UUID {
	t.Helper()
	mediaID := f.seedMedia(t, libraryID, mediaType)
	var age any
	if certAge >= 0 {
		age = certAge
	}
	f.exec(`UPDATE media SET poster_url = NULLIF($2, ''), certification_age = $3 WHERE id = $1`,
		mediaID, poster, age)
	return mediaID
}

func (f *authzFixture) seedUserList(t *testing.T, userID uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO user_lists (id, user_id, name) VALUES ($1, $2, 'covers-list')`, id, userID)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM user_lists WHERE id = $1`, id) })
	return id
}

func (f *authzFixture) addListItem(t *testing.T, listID, mediaID uuid.UUID, position int) {
	t.Helper()
	f.exec(`INSERT INTO user_list_items (list_id, media_id, position) VALUES ($1, $2, $3)`,
		listID, mediaID, position)
}

func TestListCoverURLsRespectGrantsAndKidsMode(t *testing.T) {
	t.Run("a library the viewer holds no grant for contributes nothing", func(t *testing.T) {
		f := newAuthzFixture(t)
		listID := f.seedUserList(t, f.viewer)
		blocked := f.seedPosterMedia(t, f.seedLibrary(t, false), "movie", "list-ungranted.jpg", 0)
		allowed := f.seedPosterMedia(t, f.seedLibrary(t, true), "movie", "list-granted.jpg", 0)
		f.addListItem(t, listID, blocked, 0)
		f.addListItem(t, listID, allowed, 1)

		entries := f.fetchEntries(t, "/api/lists", "lists", f.viewerToken, false)
		urls, _ := coverURLsOf(t, entryOf(t, entries, listID))
		if want := []string{"list-granted.jpg"}; !slices.Equal(urls, want) {
			t.Errorf("cover_urls are %v, want %v", urls, want)
		}
	})

	// Music rows are exempt from the age check but never from the library allow-list
	t.Run("kids mode keeps allow-listed age-passing covers and audio", func(t *testing.T) {
		f := newAuthzFixture(t)
		listID := f.seedUserList(t, f.admin)
		allowListed := f.seedLibrary(t, false)
		offList := f.seedLibrary(t, false)
		f.exec(`INSERT INTO kids_library_permissions (user_id, library_id) VALUES ($1, $2)`,
			f.admin, allowListed)
		t.Cleanup(func() {
			_, _ = f.db.Exec(`DELETE FROM kids_library_permissions WHERE library_id = $1`, allowListed)
		})

		f.addListItem(t, listID, f.seedPosterMedia(t, allowListed, "movie", "kids-movie.jpg", 6), 0)
		f.addListItem(t, listID, f.seedPosterMedia(t, allowListed, "movie", "kids-overage.jpg", 18), 1)
		f.addListItem(t, listID, f.seedPosterMedia(t, allowListed, "movie", "kids-unrated.jpg", -1), 2)
		f.addListItem(t, listID, f.seedPosterMedia(t, allowListed, "music", "kids-music.jpg", -1), 3)
		f.addListItem(t, listID, f.seedPosterMedia(t, offList, "movie", "kids-offlist.jpg", 0), 4)

		entries := f.fetchEntries(t, "/api/lists", "lists", f.adminToken, true)
		urls, _ := coverURLsOf(t, entryOf(t, entries, listID))
		if want := []string{"kids-movie.jpg", "kids-music.jpg"}; !slices.Equal(urls, want) {
			t.Errorf("cover_urls are %v, want %v", urls, want)
		}
	})
}

func TestListItemCountRespectsLibraryGrants(t *testing.T) {
	f := newAuthzFixture(t)
	listID := f.seedUserList(t, f.viewer)
	f.addListItem(t, listID, f.seedPosterMedia(t, f.seedLibrary(t, false), "movie", "", 0), 0)
	f.addListItem(t, listID, f.seedPosterMedia(t, f.seedLibrary(t, true), "movie", "", 0), 1)

	entries := f.fetchEntries(t, "/api/lists", "lists", f.viewerToken, false)
	if got := countOf(t, entryOf(t, entries, listID), "item_count"); got != 1 {
		t.Errorf("item_count is %d, want only the granted item counted", got)
	}
}

func (f *authzFixture) shareList(t *testing.T, listID, userID uuid.UUID) {
	t.Helper()
	f.exec(`INSERT INTO user_list_shares (list_id, user_id) VALUES ($1, $2)`, listID, userID)
}

func boolOf(t *testing.T, entry map[string]json.RawMessage, key string) bool {
	t.Helper()
	var b bool
	if err := json.Unmarshal(entry[key], &b); err != nil {
		t.Fatalf("decode %s: %v", key, err)
	}
	return b
}

func TestSharedListAppearsInViewerListingWithOwnerFlag(t *testing.T) {
	f := newAuthzFixture(t)
	shared := f.seedUserList(t, f.admin)
	f.shareList(t, shared, f.viewer)
	own := f.seedUserList(t, f.viewer)
	unshared := f.seedUserList(t, f.admin)

	entries := f.fetchEntries(t, "/api/lists", "lists", f.viewerToken, false)
	if boolOf(t, entryOf(t, entries, shared), "owner") {
		t.Error("a shared list must report owner false to the viewer")
	}
	if !boolOf(t, entryOf(t, entries, own), "owner") {
		t.Error("the viewer's own list must report owner true")
	}
	if _, present := entries[unshared.String()]; present {
		t.Error("an unshared foreign list leaked into the listing")
	}
}

func TestPublicListReachableByDirectFetchButAbsentFromListing(t *testing.T) {
	f := newAuthzFixture(t)
	public := f.seedUserList(t, f.admin)
	f.exec(`UPDATE user_lists SET is_public = TRUE WHERE id = $1`, public)

	entries := f.fetchEntries(t, "/api/lists", "lists", f.viewerToken, false)
	if _, present := entries[public.String()]; present {
		t.Error("a public list must not appear in another user's listing")
	}
	recorder := f.do(t, http.MethodGet, "/api/lists/"+public.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Errorf("direct fetch of a public list answered %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
}

func TestSharedListDetailFiltersItemsByViewerGrants(t *testing.T) {
	f := newAuthzFixture(t)
	listID := f.seedUserList(t, f.admin)
	f.shareList(t, listID, f.viewer)
	granted := f.seedPosterMedia(t, f.seedLibrary(t, true), "movie", "", 0)
	f.addListItem(t, listID, f.seedPosterMedia(t, f.seedLibrary(t, false), "movie", "", 0), 0)
	f.addListItem(t, listID, granted, 1)

	recorder := f.do(t, http.MethodGet, "/api/lists/"+listID.String(), "", f.viewerToken, false)
	if recorder.Code != http.StatusOK {
		t.Fatalf("shared list detail answered %d: %s", recorder.Code, recorder.Body.String())
	}
	var body struct {
		List  map[string]json.RawMessage   `json:"list"`
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list detail: %v", err)
	}
	if boolOf(t, body.List, "owner") {
		t.Error("the shared detail must report owner false to the viewer")
	}
	if len(body.Items) != 1 {
		t.Fatalf("the viewer sees %d items, want only the granted one", len(body.Items))
	}
	var itemID string
	if err := json.Unmarshal(body.Items[0]["id"], &itemID); err != nil {
		t.Fatalf("decode item id: %v", err)
	}
	if itemID != granted.String() {
		t.Errorf("the visible item is %s, want the granted %s", itemID, granted)
	}
}

func TestSharedListIsReadOnlyForViewer(t *testing.T) {
	f := newAuthzFixture(t)
	listID := f.seedUserList(t, f.admin)
	f.shareList(t, listID, f.viewer)
	mediaID := f.seedPosterMedia(t, f.seedLibrary(t, true), "movie", "", 0)
	f.addListItem(t, listID, mediaID, 0)
	path := "/api/lists/" + listID.String()

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"rename", http.MethodPut, path, `{"name":"hijacked"}`},
		{"delete", http.MethodDelete, path, ""},
		{"add item", http.MethodPost, path + "/items", `{"media_id":"` + mediaID.String() + `"}`},
		{"remove item", http.MethodDelete, path + "/items/" + mediaID.String(), ""},
		{"reorder", http.MethodPut, path + "/order", `{"media_ids":["` + mediaID.String() + `"]}`},
	}
	for _, tc := range cases {
		if recorder := f.do(t, tc.method, tc.path, tc.body, f.viewerToken, false); recorder.Code != http.StatusNotFound {
			t.Errorf("%s by the viewer answered %d, want 404", tc.name, recorder.Code)
		}
	}
	var name string
	var itemCount int
	if err := f.db.QueryRow(`
		SELECT ul.name, (SELECT COUNT(*) FROM user_list_items i WHERE i.list_id = ul.id)
		FROM user_lists ul WHERE ul.id = $1
	`, listID).Scan(&name, &itemCount); err != nil {
		t.Fatalf("read list back: %v", err)
	}
	if name != "covers-list" || itemCount != 1 {
		t.Errorf("a viewer mutation went through, name %q with %d items", name, itemCount)
	}
}

func TestFavoritesListCannotBeShared(t *testing.T) {
	f := newAuthzFixture(t)
	listID := f.seedUserList(t, f.admin)
	f.exec(`UPDATE user_lists SET is_favorites = TRUE WHERE id = $1`, listID)
	path := "/api/lists/" + listID.String() + "/shares"

	if recorder := f.do(t, http.MethodPut, path, `{"user_ids":["`+f.viewer.String()+`"]}`, f.adminToken, false); recorder.Code != http.StatusBadRequest {
		t.Errorf("sharing a favorites list answered %d, want 400", recorder.Code)
	}
	if recorder := f.do(t, http.MethodGet, path, "", f.adminToken, false); recorder.Code != http.StatusBadRequest {
		t.Errorf("reading shares of a favorites list answered %d, want 400", recorder.Code)
	}
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM user_list_shares WHERE list_id = $1`, listID).Scan(&count); err != nil {
		t.Fatalf("count shares: %v", err)
	}
	if count != 0 {
		t.Errorf("the favorites list gained %d share rows, want 0", count)
	}
}

func TestListSharesAreOwnerOnly(t *testing.T) {
	f := newAuthzFixture(t)
	listID := f.seedUserList(t, f.admin)
	f.shareList(t, listID, f.viewer)
	path := "/api/lists/" + listID.String() + "/shares"

	if recorder := f.do(t, http.MethodGet, path, "", f.viewerToken, false); recorder.Code != http.StatusForbidden {
		t.Errorf("share listing by a non-owner answered %d, want 403", recorder.Code)
	}
	if recorder := f.do(t, http.MethodPut, path, `{"user_ids":[]}`, f.viewerToken, false); recorder.Code != http.StatusNotFound {
		t.Errorf("share update by a non-owner answered %d, want 404", recorder.Code)
	}
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM user_list_shares WHERE list_id = $1`, listID).Scan(&count); err != nil {
		t.Fatalf("count shares: %v", err)
	}
	if count != 1 {
		t.Errorf("a non-owner rewrote the share set, %d rows left", count)
	}
}
