// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a collection the caller may not see answers like a missing one, and that a database failure answers neither

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type collectionKind struct {
	name     string
	scope    shareScope
	basePath string
	seed     func(t *testing.T, f *authzFixture, owner uuid.UUID) uuid.UUID
	handler  func(f *authzFixture) gin.HandlerFunc
}

var collectionKinds = []collectionKind{
	{
		"playlist", playlistShareScope, "/api/playlists/",
		func(t *testing.T, f *authzFixture, owner uuid.UUID) uuid.UUID { return f.seedPlaylist(t, owner) },
		func(f *authzFixture) gin.HandlerFunc { return f.server.getPlaylist },
	},
	{
		"list", userListShareScope, "/api/lists/",
		func(t *testing.T, f *authzFixture, owner uuid.UUID) uuid.UUID { return f.seedUserList(t, owner) },
		func(f *authzFixture) gin.HandlerFunc { return f.server.getUserList },
	},
}

// Calls the handler without the router, since the auth middleware cannot pass a closed database
func (f *authzFixture) getByPathID(handler gin.HandlerFunc, userID, id uuid.UUID) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Params = gin.Params{{Key: "id", Value: id.String()}}
	c.Set("user_id", userID.String())
	handler(c)
	return recorder
}

func TestAHiddenCollectionAnswersExactlyLikeAMissingOne(t *testing.T) {
	for _, kind := range collectionKinds {
		t.Run(kind.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			hidden := kind.seed(t, f, f.admin)
			if rec := f.do(t, http.MethodGet, kind.basePath+hidden.String(), "", f.adminToken, false); rec.Code != http.StatusOK {
				t.Fatalf("the owner answered %d, want 200: %s", rec.Code, rec.Body.String())
			}

			missing := f.do(t, http.MethodGet, kind.basePath+uuid.NewString(), "", f.viewerToken, false)
			private := f.do(t, http.MethodGet, kind.basePath+hidden.String(), "", f.viewerToken, false)
			if missing.Code != http.StatusNotFound || private.Code != http.StatusNotFound {
				t.Fatalf("missing answered %d and hidden %d, want 404 for both", missing.Code, private.Code)
			}
			if missing.Body.String() != private.Body.String() {
				t.Errorf("hidden answers %s while missing answers %s, which tells a stranger the %s exists",
					private.Body.String(), missing.Body.String(), kind.name)
			}
		})
	}
}

func TestAFailedViewCheckNeverAllows(t *testing.T) {
	for _, kind := range collectionKinds {
		t.Run(kind.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			id := kind.seed(t, f, f.viewer)
			if allowed, err := f.server.userCanViewCollection(kind.scope, f.viewer, id); err != nil || !allowed {
				t.Fatalf("the owner's check = (%v, %v), want (true, nil)", allowed, err)
			}
			if allowed, err := f.server.userCanViewCollection(kind.scope, f.viewer, uuid.New()); err != nil || allowed {
				t.Errorf("a missing %s = (%v, %v), want (false, nil)", kind.name, allowed, err)
			}
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			allowed, err := f.server.userCanViewCollection(kind.scope, f.viewer, id)
			if err == nil || allowed {
				t.Errorf("a closed database = (%v, %v), want false with the error", allowed, err)
			}
		})
	}
}

func TestADatabaseFailureAnswers500AndNever404(t *testing.T) {
	for _, kind := range collectionKinds {
		t.Run(kind.name+" with a closed database", func(t *testing.T) {
			f := newAuthzFixture(t)
			id := kind.seed(t, f, f.viewer)
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			if rec := f.getByPathID(kind.handler(f), f.viewer, id); rec.Code != http.StatusInternalServerError {
				t.Errorf("answered %d, want 500: %s", rec.Code, rec.Body.String())
			}
		})
	}

	playlist, list := collectionKinds[0], collectionKinds[1]
	cases := []struct {
		name  string
		kind  collectionKind
		fault string
	}{
		{"a failed access check", playlist, `ALTER TABLE playlist_shares RENAME TO playlist_shares_gone`},
		{"a failed playlist read", playlist, `ALTER TABLE playlists RENAME COLUMN cover_url TO cover_url_gone`},
		{"a failed ghost track read", playlist, `ALTER TABLE playlist_ghost_tracks RENAME TO playlist_ghost_tracks_gone`},
		{"a failed list read", list, `ALTER TABLE user_lists RENAME COLUMN description TO description_gone`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			id := tc.kind.seed(t, f, f.viewer)
			f.exec(tc.fault)
			rec := f.do(t, http.MethodGet, tc.kind.basePath+id.String(), "", f.viewerToken, false)
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("answered %d, want 500: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAFailedOwnerCheckAnswers500WhereAMissingCollectionAnswers404(t *testing.T) {
	playlist, list := collectionKinds[0], collectionKinds[1]
	faults := map[string]string{
		playlist.name: `ALTER TABLE playlists RENAME COLUMN owner_id TO owner_id_gone`,
		list.name:     `ALTER TABLE user_lists RENAME COLUMN user_id TO user_id_gone`,
	}
	routes := []struct {
		name           string
		kind           collectionKind
		method, suffix string
		body           string
	}{
		{"playlist update", playlist, http.MethodPut, "", `{"name": "Renamed"}`},
		{"track add", playlist, http.MethodPost, "/tracks", `{"media_file_id": "` + uuid.NewString() + `"}`},
		{"track removal", playlist, http.MethodDelete, "/tracks/" + uuid.NewString(), ""},
		{"ghost track removal", playlist, http.MethodDelete, "/ghost-tracks/" + uuid.NewString(), ""},
		{"playlist shares", playlist, http.MethodGet, "/shares", ""},
		{"playlist share update", playlist, http.MethodPut, "/shares", `{"user_ids": []}`},
		{"list shares", list, http.MethodGet, "/shares", ""},
		{"list share update", list, http.MethodPut, "/shares", `{"user_ids": []}`},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			id := route.kind.seed(t, f, f.viewer)
			if rec := f.do(t, route.method, route.kind.basePath+uuid.NewString()+route.suffix, route.body, f.viewerToken, false); rec.Code != http.StatusNotFound {
				t.Fatalf("a missing %s answered %d, want 404: %s", route.kind.name, rec.Code, rec.Body.String())
			}
			f.exec(faults[route.kind.name])
			if rec := f.do(t, route.method, route.kind.basePath+id.String()+route.suffix, route.body, f.viewerToken, false); rec.Code != http.StatusInternalServerError {
				t.Errorf("a failed owner check answered %d, want 500: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestOnlyAdministratorsSeeAddressesInTheShareDialog(t *testing.T) {
	for _, kind := range collectionKinds {
		t.Run(kind.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			for _, tc := range []struct {
				name  string
				owner uuid.UUID
				token string
				shown bool
			}{
				{"viewer", f.viewer, f.viewerToken, false},
				{"administrator", f.admin, f.adminToken, true},
			} {
				rec := f.do(t, http.MethodGet, kind.basePath+kind.seed(t, f, tc.owner).String()+"/shares", "", tc.token, false)
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"username"`) {
					t.Fatalf("%s answered %d: %s", tc.name, rec.Code, rec.Body.String())
				}
				if shown := strings.Contains(rec.Body.String(), `"email"`); shown != tc.shown {
					t.Errorf("%s sees addresses = %v, want %v: %s", tc.name, shown, tc.shown, rec.Body.String())
				}
			}
		})
	}
}
