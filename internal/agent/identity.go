package agent

import (
	"encoding/json"
	"log"
	"os"
	"sync"
	"time"

	"screwlogger/internal/protocol"
)

// identityState is the designer identification of the current Windows sign-in,
// persisted to <data_dir>/designer.json so an agent restart mid-day (an
// auto-update, a crash) does not ask again.
type identityState struct {
	LogonID      string `json:"logon_id"` // which Windows sign-in this belongs to
	Code         string `json:"code,omitempty"`
	Name         string `json:"name,omitempty"`
	IdentifiedAt int64  `json:"identified_at,omitempty"`
	LockedAt     int64  `json:"locked_at,omitempty"`  // unix seconds the session locked, 0 if unlocked
	Registered   bool   `json:"registered,omitempty"` // the server has recorded this code/name
}

// IdentityTracker decides when the sign-in popup must ask who is using the PC,
// and holds the answer that heartbeats and share events are tagged with:
//
//   - a new Windows sign-in (a different logon ID) starts unidentified;
//   - an unlock after the session was locked for at least relock asks again;
//   - a reboot forgets the answer (logon IDs restart after a reboot, so an
//     identification older than the boot is discarded on load).
//
// It is safe for concurrent use: the service's identity loop writes it while
// the heartbeat path reads Code.
type IdentityTracker struct {
	mu     sync.Mutex
	path   string
	relock time.Duration
	now    func() time.Time
	st     identityState
}

// NewIdentityTracker loads the persisted state at path. bootTime is when the
// OS started; an identification from before it belongs to an earlier boot.
func NewIdentityTracker(path string, relock time.Duration, bootTime time.Time, now func() time.Time) *IdentityTracker {
	t := &IdentityTracker{path: path, relock: relock, now: now}
	if b, err := os.ReadFile(path); err == nil {
		var st identityState
		if json.Unmarshal(b, &st) == nil && st.IdentifiedAt >= bootTime.Unix() {
			t.st = st
		}
	}
	return t
}

// Code returns the current designer code, "" while nobody has identified.
func (t *IdentityTracker) Code() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.st.Code
}

// Observe records which sign-in is on the console ("" for none) and reports
// whether the popup must ask. A different sign-in than the one identified
// clears the designer, so its activity is never attributed to the previous
// person.
func (t *IdentityTracker) Observe(logonID string) (needsPrompt bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if logonID != t.st.LogonID {
		t.st = identityState{LogonID: logonID}
		t.saveLocked()
	}
	return logonID != "" && t.st.Code == ""
}

// Identify stores the designer entered for the sign-in logonID.
func (t *IdentityTracker) Identify(logonID string, d protocol.Designer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.st = identityState{LogonID: logonID, Code: d.Code, Name: d.Name, IdentifiedAt: t.now().Unix()}
	t.saveLocked()
}

// Locked notes that the session was locked (the first lock time wins).
func (t *IdentityTracker) Locked() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.st.LockedAt == 0 {
		t.st.LockedAt = t.now().Unix()
		t.saveLocked()
	}
}

// Unlocked notes an unlock. After a lock of at least relock the designer is
// cleared, so the next Observe asks again; it reports whether that happened.
func (t *IdentityTracker) Unlocked() (expired bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.st.LockedAt == 0 {
		return false
	}
	expired = t.now().Sub(time.Unix(t.st.LockedAt, 0)) >= t.relock
	t.st.LockedAt = 0
	if expired {
		t.st.Code, t.st.Name, t.st.IdentifiedAt, t.st.Registered = "", "", 0, false
	}
	t.saveLocked()
	return expired
}

// PendingRegistration returns the identified designer while the server has not
// yet recorded it.
func (t *IdentityTracker) PendingRegistration() (protocol.Designer, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.st.Code == "" || t.st.Registered {
		return protocol.Designer{}, false
	}
	return protocol.Designer{Code: t.st.Code, Name: t.st.Name}, true
}

// MarkRegistered records that the server stored the designer, adopting the
// server's name for the code (the first name ever entered wins).
func (t *IdentityTracker) MarkRegistered(d protocol.Designer) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.st.Code != d.Code {
		return // someone else identified meanwhile
	}
	t.st.Registered, t.st.Name = true, d.Name
	t.saveLocked()
}

func (t *IdentityTracker) saveLocked() {
	b, _ := json.Marshal(t.st)
	if err := os.WriteFile(t.path, b, 0o600); err != nil {
		log.Printf("designer: save %s: %v", t.path, err)
	}
}

// PromptInput is what the service hands the sign-in popup process on stdin:
// the server's designer registry (to fill in known names) and the PC's name.
type PromptInput struct {
	Known []protocol.Designer `json:"known"`
	PC    string              `json:"pc"`
}
