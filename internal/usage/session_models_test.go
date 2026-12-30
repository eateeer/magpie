package usage

import (
	"strconv"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/settings"
)

// A full block and a growing tail must count once each, including sessions
// outside the top 100 and records that are later cleared in Settings.
func TestSessionModelsAcrossRefresh(t *testing.T) {
	pageHome(t)
	now := holdClock(t, time.Now())
	r := Record{Time: now.Add(-time.Hour), Agent: "oar", Model: "m", Provider: "relay", Input: 5, Output: 2, Status: 200}
	for i := 0; i < logBlockRows+3; i++ {
		r.Session = strconv.Itoa(i)
		Append(r)
	}
	// Returned totals belong to the caller, even for the settled prefix.
	first := SessionModels(All, nil)
	if len(first) != logBlockRows+3 {
		t.Fatalf("first read has %d sessions", len(first))
	}
	clear(first)
	r.Session = "0"
	Append(r)
	for range 2 {
		got := SessionModels(All, nil)
		if len(got) != logBlockRows+3 || got[SessionModel{ShareSession{Session: "0"}, "m"}].Calls != 2 || got[SessionModel{ShareSession{Session: "1"}, "m"}].Input != 5 {
			t.Fatal("refresh dropped a session or counted a block twice")
		}
	}
	s := settings.Load()
	s.UsageCleared = []settings.UsageClear{{Provider: "relay", Model: "m", At: now.UnixMilli()}}
	if err := settings.Save(s); err != nil {
		t.Fatal(err)
	}
	if got := SessionModels(All, nil); len(got) != 0 {
		t.Fatal("a cleared request was still present in the member split")
	}
}
