package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"screwlogger/internal/protocol"
)

// ErrUnknownDesigner is returned when renaming a code that was never registered.
var ErrUnknownDesigner = errors.New("unknown designer")

// DesignerRow is one registry entry for the admin UI.
type DesignerRow struct {
	Code      string `json:"code"`
	Name      string `json:"name"`
	FirstSeen int64  `json:"first_seen"`
	LastSeen  int64  `json:"last_seen"`
}

// RegisterDesigner records a designer identification. The first name entered
// for a code is kept: a later sign-in with a different spelling never renames
// someone (renaming is an admin action). Returns the stored entry.
func (s *Store) RegisterDesigner(code, name string) (protocol.Designer, error) {
	now := time.Now().Unix()
	if _, err := s.db.Exec(`INSERT INTO designers (code, name, first_seen, last_seen) VALUES (?, ?, ?, ?)
		ON CONFLICT(code) DO UPDATE SET last_seen = excluded.last_seen`, code, name, now, now); err != nil {
		return protocol.Designer{}, err
	}
	d := protocol.Designer{Code: code}
	err := s.db.QueryRow(`SELECT name FROM designers WHERE code = ?`, code).Scan(&d.Name)
	return d, err
}

// ListDesigners returns the registry ordered by code.
func (s *Store) ListDesigners() ([]DesignerRow, error) {
	rows, err := s.db.Query(`SELECT code, name, first_seen, last_seen FROM designers ORDER BY code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DesignerRow{}
	for rows.Next() {
		var d DesignerRow
		if err := rows.Scan(&d.Code, &d.Name, &d.FirstSeen, &d.LastSeen); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// RenameDesigner sets the display name of a registered code.
func (s *Store) RenameDesigner(code, name string) error {
	res, err := s.db.Exec(`UPDATE designers SET name = ? WHERE code = ?`, name, code)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrUnknownDesigner
	}
	return nil
}

// DeviceDesignersList serves GET /v1/designers to agents (device token): the
// registry the sign-in popup uses to fill in a known code's name.
func DeviceDesignersList(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authDevice(store, w, r) {
			return
		}
		rows, err := store.ListDesigners()
		if err != nil {
			log.Printf("designers: list: %v", err)
			writeErr(w, http.StatusInternalServerError, "storage error")
			return
		}
		out := make([]protocol.Designer, len(rows))
		for i, d := range rows {
			out[i] = protocol.Designer{Code: d.Code, Name: d.Name}
		}
		writeJSON(w, out)
	}
}

// DeviceDesignerRegister serves POST /v1/designers (device token): an agent
// reporting who identified at sign-in. It answers with the stored entry, whose
// name wins over the one sent when the code was already known.
func DeviceDesignerRegister(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !authDevice(store, w, r) {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var in protocol.Designer
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body")
			return
		}
		code, err := protocol.NormalizeDesignerCode(in.Code)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		name, err := protocol.NormalizeDesignerName(in.Name)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		d, err := store.RegisterDesigner(code, name)
		if err != nil {
			log.Printf("designers: register %s: %v", code, err)
			writeErr(w, http.StatusInternalServerError, "storage error")
			return
		}
		writeJSON(w, d)
	}
}

func handleDesignersList(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := store.ListDesigners()
		if err != nil {
			log.Printf("admin api: designers: %v", err)
			writeErr(w, http.StatusInternalServerError, "storage error")
			return
		}
		writeJSON(w, rows)
	}
}

// handleDesignerRename serves PUT /admin/api/designers/name {code, name}. The
// code travels in the body, not the path: codes may contain "/", "?" or "#".
func handleDesignerRename(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed JSON body")
			return
		}
		name, err := protocol.NormalizeDesignerName(body.Name)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		code := body.Code
		if err := store.RenameDesigner(code, name); err != nil {
			if errors.Is(err, ErrUnknownDesigner) {
				writeErr(w, http.StatusNotFound, "unknown designer")
				return
			}
			log.Printf("admin api: rename designer %s: %v", code, err)
			writeErr(w, http.StatusInternalServerError, "storage error")
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}
}
