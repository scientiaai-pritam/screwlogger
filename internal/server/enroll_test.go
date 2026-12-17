package server_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"screwlogger/internal/protocol"
	"screwlogger/internal/server"
)

func postEnroll(t *testing.T, mux http.Handler, req protocol.EnrollRequest) (*httptest.ResponseRecorder, protocol.EnrollResponse) {
	t.Helper()
	body, _ := json.Marshal(req)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/enroll", bytes.NewReader(body)))
	var resp protocol.EnrollResponse
	if w.Code == http.StatusOK {
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatal(err)
		}
	}
	return w, resp
}

func TestEnrollRequiresConfiguredInstallKey(t *testing.T) {
	store := openTestStore(t)
	auth, _, _ := server.NewAdminAuth("s3cret")
	req := protocol.EnrollRequest{EnrollKey: "", MachineID: "guid-1", Hostname: "DESIGN-01"}

	if w, _ := postEnroll(t, server.NewMux(store, auth, nil), req); w.Code != http.StatusNotFound {
		t.Fatalf("no key configured: status = %d, want 404 (enrollment disabled)", w.Code)
	}
	mux := server.NewMux(store, auth, nil, server.WithEnrollKey("k-123"))
	for _, key := range []string{"", "wrong"} {
		req.EnrollKey = key
		if w, _ := postEnroll(t, mux, req); w.Code != http.StatusUnauthorized {
			t.Fatalf("key %q: status = %d, want 401", key, w.Code)
		}
	}
	if devs, _ := store.ListDevices(); len(devs) != 0 {
		t.Fatalf("rejected enrollments created %d devices", len(devs))
	}
}

func TestEnrollReinstallReusesDeviceAndRotatesToken(t *testing.T) {
	store := openTestStore(t)
	auth, _, _ := server.NewAdminAuth("s3cret")
	mux := server.NewMux(store, auth, nil, server.WithEnrollKey("k-123"))
	req := protocol.EnrollRequest{EnrollKey: "k-123", MachineID: "guid-1", Hostname: "DESIGN-01"}

	w, first := postEnroll(t, mux, req)
	if w.Code != http.StatusOK || first.Reused || first.Name != "DESIGN-01" {
		t.Fatalf("first enroll: status %d resp %+v", w.Code, first)
	}
	if id, err := store.DeviceIDByToken(first.Token); err != nil || id != first.DeviceID {
		t.Fatalf("first token resolves to %q, %v", id, err)
	}

	_, second := postEnroll(t, mux, req)
	if !second.Reused || second.DeviceID != first.DeviceID {
		t.Fatalf("reinstall: resp %+v, want reuse of device %s", second, first.DeviceID)
	}
	if _, err := store.DeviceIDByToken(first.Token); err == nil {
		t.Fatal("old token must stop working after re-enrollment")
	}
	if id, _ := store.DeviceIDByToken(second.Token); id != first.DeviceID {
		t.Fatal("new token must resolve to the same device")
	}

	// A revoked device is never resurrected: the same PC gets a new device.
	if err := store.RevokeDevice(first.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, third := postEnroll(t, mux, req); third.Reused || third.DeviceID == first.DeviceID {
		t.Fatalf("after revoke: resp %+v, want a new device", third)
	}
}
