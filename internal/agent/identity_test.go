package agent_test

import (
	"path/filepath"
	"testing"
	"time"

	"screwlogger/internal/agent"
	"screwlogger/internal/protocol"
)

// When the sign-in popup asks, and when the entered designer is kept.
func TestIdentityTrackerPromptRules(t *testing.T) {
	boot := time.Unix(1_000_000, 0)
	clock := boot.Add(time.Hour)
	now := func() time.Time { return clock }
	path := filepath.Join(t.TempDir(), "designer.json")
	ak := protocol.Designer{Code: "AK", Name: "Aakash"}

	tr := agent.NewIdentityTracker(path, 30*time.Minute, boot, now)
	if !tr.Observe("logon-1") {
		t.Fatal("a new sign-in must ask")
	}
	tr.Identify("logon-1", ak)
	if tr.Observe("logon-1") || tr.Code() != "AK" {
		t.Fatal("an identified sign-in must not ask again")
	}

	// Agent restart (auto-update) on the same sign-in: still identified.
	tr = agent.NewIdentityTracker(path, 30*time.Minute, boot, now)
	if tr.Observe("logon-1") || tr.Code() != "AK" {
		t.Fatal("a restart mid-sign-in must keep the designer")
	}

	// Short lock: kept. Long lock: asks again on unlock.
	tr.Locked()
	clock = clock.Add(29 * time.Minute)
	if tr.Unlocked() || tr.Observe("logon-1") {
		t.Fatal("a 29-minute lock must not ask again")
	}
	tr.Locked()
	clock = clock.Add(30 * time.Minute)
	if !tr.Unlocked() || !tr.Observe("logon-1") || tr.Code() != "" {
		t.Fatal("a 30-minute lock must clear the designer and ask again")
	}

	// A different person signing in never inherits the previous designer.
	tr.Identify("logon-1", ak)
	if !tr.Observe("logon-2") || tr.Code() != "" {
		t.Fatal("a new sign-in must start unidentified")
	}

	// After a reboot the saved answer is stale, even for a reused logon ID.
	tr.Identify("logon-2", ak)
	rebooted := clock.Add(time.Minute)
	clock = rebooted.Add(time.Minute)
	tr = agent.NewIdentityTracker(path, 30*time.Minute, rebooted, now)
	if !tr.Observe("logon-2") {
		t.Fatal("an identification from before the boot must be discarded")
	}
}
