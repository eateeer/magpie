package usage

import (
	"cmp"
	"maps"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// ShareSession keeps direct Codex calls separate until DSH confirms ownership.
// Only oar has an unmatched bucket. Unlinked Codex calls are ordinary local usage.
type ShareSession struct {
	Session string // Native conversation key used by DSH.
	Codex   bool   // Requires an explicit Codex mapping in the DSH database.
}

// SharedSession applies the same source and session precedence to all readers.
// An X-Magpie-Session override alone cannot establish a Codex identity.
func SharedSession(agent, native, session string) (ShareSession, bool) {
	switch ReportedAs(agent) {
	case "oar":
		return ShareSession{Session: cmp.Or(native, session)}, true
	case "codex":
		return ShareSession{Session: native, Codex: true}, native != ""
	}
	return ShareSession{}, false
}

// ShareHistory tracks last use independently of the selected totals period.
// Each observer owns its cursor. No DSH names or message bodies are retained.
type ShareHistory struct {
	mu     sync.Mutex             // Only serializes this viewer's reads.
	state  string                 // Clears and changes to reporting invalidate the saved prefix.
	cursor Cursor                 // VisitFrom resets this when the log is replaced.
	last   map[ShareSession]int64 // Last completion in milliseconds for each native session.
}

// Last returns the latest finished candidate request per session, including requests
// completed before today's first call. Only the unsealed log tail is revisited.
func (h *ShareHistory) Last() map[ShareSession]int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	u := summaryRun{cleared: readCleared(), renamed: provider.UsageRenames()}
	state := u.cleared.key + "|" + u.renamed.Key() + "|" + clientAgentsKey()
	if state != h.state || h.last == nil {
		h.state, h.cursor, h.last = state, Cursor{}, make(map[ShareSession]int64)
	}
	// A request carries its start time and elapsed milliseconds. Ignore retries
	// handed on to another attempt, and honor the Overview's visibility rules.
	note := func(dst map[ShareSession]int64, r Record) {
		if r.HandedOn || r.IsRejected() || !u.keep(&r) {
			return
		}
		if id, ok := SharedSession(r.Agent, r.NativeSession, r.Session); ok && id.Session != "" {
			dst[id] = max(dst[id], r.Time.UnixMilli()+max(0, r.Millis))
		}
	}
	tail := map[ShareSession]int64{}
	h.cursor = VisitFrom(time.Time{}, h.cursor, func() { clear(h.last) },
		func(r Record) { note(h.last, r) }, func(r Record) { note(tail, r) })
	out := maps.Clone(h.last)
	for id, at := range tail {
		out[id] = max(out[id], at)
	}
	return out
}
