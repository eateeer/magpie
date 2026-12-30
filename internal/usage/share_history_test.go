package usage

import (
	"testing"
	"time"

	"github.com/yetone/magpie/internal/settings"
)

// A history poll must keep completions from old days and the unfinished
// log block, but never revive a cleared or rejected call.
func TestShareHistoryRefresh(t *testing.T) {
	// Other ledger tests read the last clearance snapshot without reloading
	// settings. Never let this test's clear-all mark escape its temporary home.
	previous := clearedNow()
	t.Cleanup(func() { clearedAs.Store(previous) })
	pageHome(t)
	now := holdClock(t, time.Now())
	var history ShareHistory
	old := now.Add(-48 * time.Hour).Truncate(time.Second)
	r := Record{Time: old, Millis: 2000, Agent: "oar", Session: "a", Provider: "relay", Model: "m", Status: 200}
	for range logBlockRows {
		Append(r)
	}
	r.Time = old.Add(time.Hour)
	r.Session = "b"
	Append(r)
	r.Agent = "codex"
	r.Time = now
	Append(r)
	r.Agent, r.HandedOn = "oar", true
	Append(r)
	for range 2 {
		got := history.Last()
		if len(got) != 2 || got[ShareSession{Session: "a"}] != old.UnixMilli()+2000 || got[ShareSession{Session: "b"}] != old.Add(time.Hour).UnixMilli()+2000 {
			t.Fatal("old call or growing tail not preserved")
		}
		clear(got)
	}
	s := settings.Load()
	s.UsageCleared = []settings.UsageClear{{At: now.UnixMilli()}}
	if err := settings.Save(s); err != nil {
		t.Fatal(err)
	}
	if len(history.Last()) != 0 {
		t.Fatal("cleared usage visible")
	}
}
