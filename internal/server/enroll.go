package server

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"screwlogger/internal/protocol"
)

// maxDeviceName caps a self-reported hostname; Windows NetBIOS names are 15.
const maxDeviceName = 64

// EnrollHandler serves POST /v1/enroll: ScrewLogger-Setup.exe registering a PC
// with the shared install key. With no key configured the endpoint does not
// exist (404), so self-enrollment is off unless the server opts in. The key is
// compared in constant time and never logged.
func EnrollHandler(store *Store, enrollKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if enrollKey == "" {
			writeErr(w, http.StatusNotFound, "self-enrollment is disabled")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var req protocol.EnrollRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body")
			return
		}
		if subtle.ConstantTimeCompare([]byte(req.EnrollKey), []byte(enrollKey)) != 1 {
			log.Printf("enroll: rejected bad install key from %s", r.RemoteAddr)
			writeErr(w, http.StatusUnauthorized, "invalid install key")
			return
		}
		machineID := strings.TrimSpace(req.MachineID)
		if machineID == "" || len(machineID) > 128 {
			writeErr(w, http.StatusBadRequest, "machine_id is required")
			return
		}
		name := strings.TrimSpace(req.Hostname)
		if len(name) > maxDeviceName {
			name = name[:maxDeviceName]
		}
		if name == "" {
			name = "PC-" + machineID[:min(8, len(machineID))]
		}
		id, devName, token, reused, err := store.EnrollMachine(machineID, name)
		if err != nil {
			log.Printf("enroll: %v", err)
			writeErr(w, http.StatusInternalServerError, "storage error")
			return
		}
		how := "enrolled new"
		if reused {
			how = "re-enrolled"
		}
		log.Printf("enroll: %s device %s (%q) from %s", how, id, devName, r.RemoteAddr)
		writeJSON(w, protocol.EnrollResponse{DeviceID: id, Name: devName, Token: token, Reused: reused})
	}
}
