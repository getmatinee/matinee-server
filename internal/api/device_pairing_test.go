// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Pairing requires explicit approval and releases one device token only to the requesting TV

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/database/dbtest"
	"github.com/google/uuid"
)

// Every request goes over plain HTTP, the way a server on a home network is reached
func pairingRequest(f *authzFixture, method, path, body, token, deviceID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://watch.example.test"+path, strings.NewReader(body))
	ip := strings.ReplaceAll(f.admin.String(), "-", "")
	req.RemoteAddr = "[" + strings.Join([]string{ip[:4], ip[4:8], ip[8:12], ip[12:16], ip[16:20], ip[20:24], ip[24:28], ip[28:]}, ":") + "]:1234"
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if deviceID != "" {
		req.Header.Set(deviceHeader, deviceID)
	}
	rec := httptest.NewRecorder()
	f.server.router.ServeHTTP(rec, req)
	return rec
}

func startPairingFixture(t *testing.T, f *authzFixture) (string, string, string) {
	t.Helper()
	deviceID := uuid.NewString()
	res := pairingRequest(f, http.MethodPost, "/api/auth/device/start", `{"name":"Living room TV","platform":"Android TV","form_factor":"tv"}`, "", deviceID)
	if res.Code != http.StatusCreated {
		t.Fatalf("start: %d %s", res.Code, res.Body.String())
	}
	var data struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
		ExpiresIn  int    `json:"expires_in"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &data); err != nil {
		t.Fatal(err)
	}
	if data.DeviceCode == "" || len(data.UserCode) != 9 || data.ExpiresIn <= 0 || strings.Contains(res.Body.String(), "verification") {
		t.Fatalf("unexpected pairing response: %s", res.Body.String())
	}
	return deviceID, data.DeviceCode, data.UserCode
}

func TestDevicePairingRequiresApprovalAndConsumesOnce(t *testing.T) {
	f := newAuthzFixture(t)
	deviceID, secret, code := startPairingFixture(t, f)
	body := fmt.Sprintf(`{"device_code":%q}`, secret)
	if res := pairingRequest(f, http.MethodPost, "/api/auth/device/token", body, "", deviceID); res.Code != http.StatusAccepted {
		t.Fatalf("pending: %d %s", res.Code, res.Body.String())
	}
	path := "/api/me/device-pairing/" + code
	if res := pairingRequest(f, http.MethodPost, path, `{}`, "", ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous approval: %d", res.Code)
	}
	if res := pairingRequest(f, http.MethodPost, path, `{}`, f.viewerToken, ""); res.Code != http.StatusOK || res.Body.String() != `{"device_name":"Living room TV","status":"approved"}` {
		t.Fatalf("approval: %d %s", res.Code, res.Body.String())
	}
	if res := pairingRequest(f, http.MethodPost, path, `{}`, f.adminToken, ""); res.Code != http.StatusConflict {
		t.Fatalf("second approval: %d", res.Code)
	}
	if res := pairingRequest(f, http.MethodPost, "/api/auth/device/token", body, "", uuid.NewString()); res.Code != http.StatusBadRequest {
		t.Fatalf("another device: %d", res.Code)
	}
	var wg sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 4)
	for range 4 {
		wg.Go(func() {
			responses <- pairingRequest(f, http.MethodPost, "/api/auth/device/token", body, "", deviceID)
		})
	}
	wg.Wait()
	close(responses)
	successes := 0
	for res := range responses {
		if res.Code == http.StatusOK {
			successes++
			var device struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &device); err != nil {
				t.Fatal(err)
			}
			account := pairingRequest(f, http.MethodGet, "/api/me/account", "", device.Token, deviceID)
			if account.Code != http.StatusOK || !strings.Contains(account.Body.String(), f.viewer.String()) {
				t.Fatalf("paired account: %d %s", account.Code, account.Body.String())
			}
		} else if res.Code != http.StatusBadRequest && res.Code != http.StatusAccepted {
			t.Errorf("redemption: %d %s", res.Code, res.Body.String())
		}
	}
	if successes != 1 {
		t.Fatalf("minted %d tokens, want one", successes)
	}
	if res := pairingRequest(f, http.MethodPost, "/api/auth/device/token", body, "", deviceID); res.Code != http.StatusBadRequest {
		t.Fatalf("redemption after the token was issued: %d %s", res.Code, res.Body.String())
	}
	var count int
	if err := f.db.QueryRow(`SELECT COUNT(*) FROM device_tokens WHERE user_id = $1 AND device_id = $2`, f.viewer, webDevicePrefix+deviceID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("stored tokens = %d, error = %v", count, err)
	}
}

// Another TV must be able to start pairing while a redemption waits on the database
func TestDevicePairingRedemptionDoesNotHoldTheStore(t *testing.T) {
	f := newAuthzFixture(t)
	deviceID, secret, code := startPairingFixture(t, f)
	if res := pairingRequest(f, http.MethodPost, "/api/me/device-pairing/"+code, `{}`, f.viewerToken, ""); res.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", res.Code, res.Body.String())
	}
	guard, err := accountTransaction(context.Background(), f.db)
	if err != nil {
		t.Fatal(err)
	}
	redeemed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		redeemed <- pairingRequest(f, http.MethodPost, "/api/auth/device/token", fmt.Sprintf(`{"device_code":%q}`, secret), "", deviceID)
	}()
	time.Sleep(200 * time.Millisecond)

	started := make(chan int, 1)
	go func() {
		started <- pairingRequest(f, http.MethodPost, "/api/auth/device/start", `{"name":"Bedroom TV"}`, "", uuid.NewString()).Code
	}()
	select {
	case code := <-started:
		if code != http.StatusCreated {
			t.Errorf("start during a redemption answered %d", code)
		}
	case <-time.After(time.Second):
		t.Error("start waited on a redemption that holds the database")
	}
	if err := guard.Rollback(); err != nil {
		t.Fatal(err)
	}
	if res := <-redeemed; res.Code != http.StatusOK {
		t.Fatalf("redemption after the guard was released: %d %s", res.Code, res.Body.String())
	}
}

// Redemption authenticates as the approver, but the request and its User-Agent belong to the TV
func TestDevicePairingLeavesTheApproverDeviceAlone(t *testing.T) {
	f := newAuthzFixture(t)
	deviceID, secret, code := startPairingFixture(t, f)
	if res := pairingRequest(f, http.MethodPost, "/api/me/device-pairing/"+code, `{}`, f.viewerToken, ""); res.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", res.Code, res.Body.String())
	}
	var approverDevice string
	if err := f.db.QueryRow(`SELECT device_id FROM auth_sessions WHERE user_id = $1`, f.viewer).Scan(&approverDevice); err != nil {
		t.Fatal(err)
	}
	f.server.deviceSeenMu.Lock()
	f.server.deviceSeen = nil
	f.server.deviceSeenMu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "http://watch.example.test/api/auth/device/token", strings.NewReader(fmt.Sprintf(`{"device_code":%q}`, secret)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "MatineeTV/2.2")
	req.Header.Set(deviceHeader, deviceID)
	res := httptest.NewRecorder()
	f.server.router.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("redeem: %d %s", res.Code, res.Body.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !f.server.backgroundWork.Wait(ctx) {
		t.Fatal("device registry writes did not finish")
	}
	var agent string
	err := f.db.QueryRow(`SELECT user_agent FROM devices WHERE device_id = $1`, approverDevice).Scan(&agent)
	if err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if agent == "MatineeTV/2.2" {
		t.Errorf("the approver's device %s took the TV's User-Agent", approverDevice)
	}
}

func TestDevicePairingExpiresAndRechecksAccount(t *testing.T) {
	for _, scenario := range []string{"expired", "locked", "revoked", "kids"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAuthzFixture(t)
			deviceID, secret, code := startPairingFixture(t, f)
			res := pairingRequest(f, http.MethodPost, "/api/me/device-pairing/"+code, `{}`, f.viewerToken, "")
			if res.Code != http.StatusOK {
				t.Fatalf("approve: %d %s", res.Code, res.Body.String())
			}
			switch scenario {
			case "expired":
				f.server.devicePairings.pending[sha256Hex(secret)].ExpiresAt = time.Now().Add(-time.Second)
			case "locked":
				f.exec(`UPDATE users SET locked = TRUE WHERE id = $1`, f.viewer)
			case "revoked":
				f.exec(`DELETE FROM auth_sessions WHERE user_id = $1`, f.viewer)
			case "kids":
				f.exec(`INSERT INTO device_kids_mode (device_id, user_id, active)
					SELECT device_id, user_id, TRUE FROM auth_sessions WHERE user_id = $1
					ON CONFLICT (device_id, user_id) DO UPDATE SET active = TRUE`, f.viewer)
			}
			res = pairingRequest(f, http.MethodPost, "/api/auth/device/token", fmt.Sprintf(`{"device_code":%q}`, secret), "", deviceID)
			if res.Code < 400 {
				t.Fatalf("%s approved: %d %s", scenario, res.Code, res.Body.String())
			}
			var count int
			if err := f.db.QueryRow(`SELECT COUNT(*) FROM device_tokens WHERE user_id = $1`, f.viewer).Scan(&count); err != nil || count != 0 {
				t.Fatalf("tokens=%d err=%v", count, err)
			}
		})
	}
}

func TestDevicePairingRefusesKidsApprovalWithoutDeviceHeader(t *testing.T) {
	f := newAuthzFixture(t)
	_, _, code := startPairingFixture(t, f)
	res := pairingRequest(f, http.MethodPost, "/api/me/device-pairing/"+code, `{}`, f.kidsAdminToken, "")
	if res.Code != http.StatusForbidden {
		t.Fatalf("kids approval without header: %d %s", res.Code, res.Body.String())
	}
}

func TestDevicePairingRetriesStorageFailure(t *testing.T) {
	f := newAuthzFixture(t)
	deviceID, secret, code := startPairingFixture(t, f)
	res := pairingRequest(f, http.MethodPost, "/api/me/device-pairing/"+code, `{}`, f.viewerToken, "")
	if res.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", res.Code, res.Body.String())
	}
	restore := dbtest.FailWrites(t, f.db, "device_tokens", "INSERT")
	body := fmt.Sprintf(`{"device_code":%q}`, secret)
	res = pairingRequest(f, http.MethodPost, "/api/auth/device/token", body, "", deviceID)
	restore()
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("storage failure: %d %s", res.Code, res.Body.String())
	}
	res = pairingRequest(f, http.MethodPost, "/api/auth/device/token", body, "", deviceID)
	if res.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", res.Code, res.Body.String())
	}
}

func TestDevicePairingStoreIsBounded(t *testing.T) {
	store := &devicePairingStore{}
	for n := range devicePairingLimit * 2 {
		if _, _, ok := store.start(fmt.Sprintf("2001:db8:0:%x::", n), uuid.NewString(), deviceIdentity{}); !ok {
			t.Fatalf("client %d got no code", n)
		}
	}
	if len(store.pending) != devicePairingLimit {
		t.Fatalf("%d codes are kept, want %d", len(store.pending), devicePairingLimit)
	}
	for _, entry := range store.pending {
		entry.Authorization = "Bearer approved"
	}
	if _, _, ok := store.start("2001:db8:1::", uuid.NewString(), deviceIdentity{}); ok {
		t.Error("an approved code was dropped for a new one")
	}
	for _, entry := range store.pending {
		entry.ExpiresAt = time.Now().Add(-time.Second)
	}
	if _, _, ok := store.start("2001:db8:1::", uuid.NewString(), deviceIdentity{}); !ok || len(store.pending) != 1 {
		t.Errorf("expired pairings were retained, %d are kept", len(store.pending))
	}
}

// Everybody waits for a code from the same pool, so whoever floods it may only lose codes of its own
func TestAFloodOfPairingCodesLeavesOtherTVsAlone(t *testing.T) {
	store := &devicePairingStore{}
	_, living, ok := store.start("192.0.2.10", uuid.NewString(), deviceIdentity{Name: "Living room TV"})
	if !ok {
		t.Fatal("the first TV got no code")
	}
	for range devicePairingLimit * 2 {
		if _, _, ok := store.start("198.51.100.7", uuid.NewString(), deviceIdentity{Name: "Flood"}); !ok {
			t.Fatal("a client at its cap must replace its own oldest code")
		}
	}
	if len(store.pending) != devicePairingsPerClient+1 {
		t.Errorf("%d codes are kept, want %d of the flood and one of the TV", len(store.pending), devicePairingsPerClient)
	}
	for client := range devicePairingLimit / 3 {
		for range 5 {
			if _, _, ok := store.start(fmt.Sprintf("203.0.113.%d", client), uuid.NewString(), deviceIdentity{}); !ok {
				t.Fatal("a full pool refused a new client")
			}
		}
	}
	if name, status := store.approve(living, "Bearer session"); status != http.StatusOK || name != "Living room TV" {
		t.Errorf("approval answered %d for %q after busier clients filled the pool", status, name)
	}
}

type pairingResponseRecorder struct {
	*httptest.ResponseRecorder
	store  *devicePairingStore
	locked bool
}

func (w *pairingResponseRecorder) Write(body []byte) (int, error) {
	if w.store.mu.TryLock() {
		w.store.mu.Unlock()
	} else {
		w.locked = true
	}
	return w.ResponseRecorder.Write(body)
}

func TestDevicePairingWritesOutsideTheStoreLock(t *testing.T) {
	f := newAuthzFixture(t)
	_, _, code := startPairingFixture(t, f)
	path := "/api/me/device-pairing/" + strings.ToLower(strings.ReplaceAll(code, "-", ""))
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/api/auth/device/start", `{"name":"TV"}`, http.StatusCreated},
		{http.MethodPost, path, "{}", http.StatusOK},
		{http.MethodPost, path, "{}", http.StatusConflict},
		{http.MethodPost, path + "0", "{}", http.StatusBadRequest},
	} {
		req := httptest.NewRequest(tc.method, "http://watch.example.test"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(deviceHeader, uuid.NewString())
		req.Header.Set("Authorization", "Bearer "+f.viewerToken)
		req.RemoteAddr = "[fd00:" + f.admin.String()[:4] + "::1]:1234"
		rec := &pairingResponseRecorder{ResponseRecorder: httptest.NewRecorder(), store: &f.server.devicePairings}
		f.server.router.ServeHTTP(rec, req)
		if rec.Code != tc.status || rec.locked || rec.Body.Len() == 0 {
			t.Fatalf("%s %s: status %d, locked during write %t, body length %d", tc.method, tc.path, rec.Code, rec.locked, rec.Body.Len())
		}
	}
}
