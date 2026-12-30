package usage

import (
	"cmp"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/provider"
)

// SessionModel identifies a native conversation and the model that answered it.
// It stays in memory: neither the usage log nor the public summary changes.
type SessionModel struct {
	Session string // Native ID before any X-Magpie-Session override.
	Model   string // The requested model when the reply names none.
}

// sessionModels keeps one period's full blocks. Refreshing the tray should
// only have to revisit the tail of the log, even for a long history.
var sessionModels struct {
	sync.Mutex
	agent       string                  // Only the selected client's session/model pairs are kept.
	state       string                  // A clear, a rename or a new day invalidates the counts.
	from, until time.Time               // Rolling windows and selected ranges move independently.
	cursor      Cursor                  // VisitFrom also detects log replacement and truncation.
	counts      map[SessionModel]Totals // No DSH names or conversation text.
}

// SessionModels counts the selected agent before the page limits its session
// list. A new or renamed share is resolved by the caller on every read.
func SessionModels(agent string, p Period, zone *time.Location) map[SessionModel]Totals {
	if zone == nil {
		zone = Zone("")
	}
	now := Clock().In(zone)
	// The split needs no pricing, provider account or chart data.
	u := summaryRun{from: p.Since(now), until: p.Until(now), cleared: readCleared(), renamed: provider.UsageRenames()}
	state := u.cleared.key + "|" + u.renamed.Key() + "|" + clientAgentsKey()
	// Obtain the snapshot before taking the private cache lock.
	snapshot := readLogSnapshot()
	c := &sessionModels
	c.Lock()
	defer c.Unlock()
	if c.agent != agent || c.state != state || !c.from.Equal(u.from) || !c.until.Equal(u.until) {
		c.agent, c.state, c.from, c.until = agent, state, u.from, u.until
		c.cursor, c.counts = Cursor{}, make(map[SessionModel]Totals)
	}
	// Only the immutable prefix can be reused. The last block can grow.
	var current map[SessionModel]Totals
	count := func(dst map[SessionModel]Totals, r Record) {
		if r.IsRejected() || ReportedAs(r.Agent) != agent || !u.keep(&r) {
			return
		}
		key := SessionModel{cmp.Or(r.NativeSession, r.Session), cmp.Or(r.Served, r.Model)}
		// The packed block's decoded strings can otherwise keep that entire
		// block alive after the scan, including for an already known key.
		key.Session = strings.Clone(key.Session)
		key.Model = strings.Clone(key.Model)
		t := dst[key]
		t.count(r)
		t.Input += r.Input
		t.Output += r.Output
		t.CacheRead += r.CacheRead
		t.CacheWrite += r.CacheWrite
		dst[key] = t
	}
	c.cursor = snapshot.visitFrom(u.from, c.cursor, func() { clear(c.counts) },
		func(r Record) { count(c.counts, r) },
		func(r Record) {
			if current == nil {
				current = maps.Clone(c.counts)
			}
			count(current, r)
		})
	if current == nil {
		current = maps.Clone(c.counts)
	}
	return current
}
