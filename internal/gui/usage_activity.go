package gui

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/gateway"
	"github.com/yetone/magpie/internal/usage"
)

// sharePresence is an observation of gateway activity, not a device login.
type sharePresence struct {
	shareOwner       // Same key and label as Usage, including before the first request.
	Active     int   `json:"active"`  // Number of concurrent oar requests.
	Last       int64 `json:"last"`    // Most recent completion time, in Unix milliseconds.
	Started    int64 `json:"started"` // Most recent in-flight request's start.
}

// shareActivity distinguishes an idle gateway from one that could not be read.
type shareActivity struct {
	Available bool                      `json:"available"` // True only after a valid live reading.
	Unmatched int                       `json:"unmatched"` // Live requests without one known owner.
	Members   map[string]*sharePresence `json:"members"`   // Includes members without usage.
}

// shareClient never sends gateway metadata through a proxy or follows redirects.
var shareClient = &http.Client{
	Transport:     &http.Transport{IdleConnTimeout: 15 * time.Second},
	Timeout:       1200 * time.Millisecond,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// activeShareRequests prefers the embedded gateway. Another local Magpie
// can own the listener, in which case the loopback endpoint is authoritative.
// A missing active field must not turn an incompatible gateway into "idle".
func activeShareRequests(ctx context.Context) ([]gateway.Active, bool) {
	if gw := ServedGateway(); gw != nil {
		return gw.Active(), true
	}
	host, port, err := net.SplitHostPort(gateway.Addr())
	if err != nil {
		return nil, false
	}
	ip := net.ParseIP(host)
	if host == "" || strings.EqualFold(host, "localhost") || ip.IsUnspecified() {
		host = "127.0.0.1"
	} else if !ip.IsLoopback() {
		return nil, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/v1/magpie/concurrency", nil)
	if err != nil {
		return nil, false
	}
	resp, err := shareClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	// The gateway also sends provider lanes. Only its active rows are needed.
	var data struct {
		Object string           `json:"object"`
		Active []gateway.Active `json:"active"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&data) != nil || data.Object != "concurrency" || data.Active == nil {
		return nil, false
	}
	return data.Active, true
}

// shareRoster reads enabled share members, including those with no sessions.
// Exclude the host admin and use the same session join as historical totals.
func shareRoster(ctx context.Context) (map[string]*sharePresence, shareIndex) {
	db, done := openShareDB()
	if db == nil {
		return nil, nil
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	remarks, _ := readShareRemarks()
	owners := readShareOwners(ctx, db, remarks)
	if owners == nil {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id, username FROM user
		WHERE role='user' AND COALESCE(banned,0)=0 AND username<>''`)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	members := make(map[string]*sharePresence)
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) != nil {
			return nil, nil
		}
		// Recreating a username must not give a new person the old remark.
		owner := shareIdentity(id, name, remarks)
		members[owner.ID] = &sharePresence{shareOwner: owner}
	}
	if rows.Err() != nil {
		return nil, nil
	}
	return members, owners
}

// readShareActivity releases the SQLite connection before reading the log or
// waiting on the gateway. No session identifier is included in the result.
func readShareActivity(ctx context.Context, history *usage.ShareHistory) shareActivity {
	members, owners := shareRoster(ctx)
	if members == nil {
		return shareActivity{}
	}
	for sid, at := range history.Last() {
		if m := members[owners[sid].ID]; m != nil {
			m.Last = max(m.Last, at)
		}
	}
	active, ok := activeShareRequests(ctx)
	result := shareActivity{Available: ok, Members: members}
	for _, req := range active {
		if usage.ReportedAs(req.Agent) != "oar" {
			continue
		}
		m := members[owners[req.Session].ID]
		if m == nil {
			result.Unmatched++
			continue
		}
		m.Active++
		m.Started = max(m.Started, req.Started.UnixMilli())
	}
	return result
}
