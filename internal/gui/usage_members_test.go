package gui

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/usage"
)

// Exercise the native route with a DSH writer still connected, as on a sharing Mac.
func TestUsageShareMembers(t *testing.T) {
	sandboxHome(t)
	root := filepath.Join(t.TempDir(), "DSH #1")
	t.Setenv("DSH_HOME", root)
	dir := filepath.Join(root, "agent-remote")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// No credential, message or prompt columns are needed for attribution.
	if _, err = db.Exec(`PRAGMA journal_mode=WAL;
		CREATE TABLE user(id INTEGER PRIMARY KEY, username TEXT);
		CREATE TABLE acp_sessions(native_session_id TEXT, user_id INTEGER);
		INSERT INTO user VALUES (1,'laptop'), (2,'desktop');
		INSERT INTO acp_sessions VALUES ('alpha',1), ('alpha',1), ('beta',2),
			('fork',2), ('both',1), ('both',2), ('',1), (NULL,1);`); err != nil {
		t.Fatal(err)
	}
	// The first and last calls are outside the selected day in Shanghai.
	at := time.Date(2026, 10, 1, 16, 0, 0, 0, time.UTC)
	r := usage.Record{Time: at.Add(-time.Minute), Agent: "oar", Provider: "relay", Model: "auto", Served: "picked", Session: "beta", NativeSession: "alpha", Input: 10, Output: 3, Reasoning: 2, CacheRead: 18, CacheWrite: 7, Status: 200}
	usage.Append(r)
	r.Time = at
	usage.Append(r)
	r.Agent = "codex"
	usage.Append(r)
	r.Agent, r.NativeSession, r.Served, r.Model = "oar", "", "", "small"
	usage.Append(r)
	r.Session, r.HandedOn, r.Status = "fork", true, 500
	usage.Append(r)
	r.HandedOn, r.Status, r.Model = false, 499, "large"
	usage.Append(r)
	r.Rejected = true
	usage.Append(r)
	// An ambiguous owner or a mismatched native ID cannot fall back to beta.
	r.Rejected, r.Status, r.Session, r.NativeSession = false, 200, "beta", "both"
	usage.Append(r)
	r.NativeSession = "gone"
	usage.Append(r)
	r.Time, r.NativeSession = at.Add(24*time.Hour), "alpha"
	usage.Append(r)

	// The aggregate is only available on the desktop, never to a browser.
	get := func(host Windows, path string, code int) string {
		t.Helper()
		mux := http.NewServeMux()
		usageRoutes(mux, host)
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path+sep+"period=2026-10-02..2026-10-02&tz=Asia%2FShanghai", nil))
		if w.Code != code {
			t.Fatalf("%s: got %d, want %d", path, w.Code, code)
		}
		return w.Body.String()
	}
	const path = "/api/usage/share"
	get(webHost{}, path, http.StatusNotFound)
	if got := get(folderOnly{}, "/api/usage", 200); !strings.Contains(got, `"calls":6`) || strings.Contains(got, "laptop") {
		t.Fatal("ordinary Usage should keep its totals without member names")
	}
	// No session identifier or unneeded DSH field should reach the panel.
	body := get(folderOnly{}, path, 200)
	if strings.Contains(body, "alpha") || strings.Contains(body, "beta") {
		t.Fatal("native session ID in panel response")
	}
	var groups []struct {
		Name string
		usage.Totals
		Models []struct {
			Name string
			usage.Totals
		}
	}
	if err := json.Unmarshal([]byte(body), &groups); err != nil {
		t.Fatal(err)
	}
	if len(groups) != 3 {
		t.Fatalf("got %d member groups", len(groups))
	}
	d, l, unknown := groups[0], groups[1], groups[2]
	if d.Name != "desktop" || d.Calls != 2 || d.Input != 30 || d.Output != 9 || d.CacheRead != 54 || d.CacheWrite != 21 || len(d.Models) != 2 {
		t.Fatal("lost a model, counted a retry twice, or dropped its tokens")
	}
	if d.Models[0].Name != "small" || d.Models[0].Calls != 1 || d.Models[0].Input != 20 || d.Models[1].Name != "large" {
		t.Fatal("per-model totals differ")
	}
	if l.Name != "laptop" || l.Calls != 1 || l.Output != 3 || len(l.Models) != 1 || l.Models[0].Name != "picked" {
		t.Fatal("wrong native owner, time boundary or served model")
	}
	if unknown.Name != "" || unknown.Calls != 2 || unknown.Input != 20 {
		t.Fatal("ambiguous sessions must stay unmatched")
	}
	// Both Usage views ask explicitly for the local member split. The
	// overview is additive only in presentation, never in its totals.
	overview := get(folderOnly{}, "/api/usage?members=1", 200)
	var split struct {
		Calls   int
		Members []struct{ ID, Name string }
	}
	if err := json.Unmarshal([]byte(overview), &split); err != nil || split.Calls != 6 || len(split.Members) != 3 {
		t.Fatal("overview must include three member rows and preserve the global total")
	}
	key := split.Members[1].ID
	if key == "" || key == "laptop" || split.Members[1].Name != "laptop" {
		t.Fatal("missing opaque member key")
	}
	// The native owner wins even when the effective session belongs to
	// another member. Count the full period before slicing the page.
	const requests = "/api/usage/requests?members=1"
	for _, c := range []struct {
		pick  string
		calls int
		input int
	}{
		{"", 6, 70}, {key, 1, 10}, {split.Members[0].ID + "&limit=1", 2, 30},
		{"unmatched", 2, 20}, {"other", 1, 10}, {"gone", 0, 0},
		{key + "&provider=missing", 0, 0}, {key + "&label=missing", 0, 0},
	} {
		var page struct {
			Calls, Input int
			Members      []struct{ ID, Name string }
			Rows         []struct{ Member string }
		}
		reply := get(folderOnly{}, requests+"&member="+c.pick, 200)
		if err := json.Unmarshal([]byte(reply), &page); err != nil || len(page.Members) != 2 || page.Calls != c.calls || page.Input != c.input {
			t.Fatalf("member %q returned %d requests, %d input and %d choices", c.pick, page.Calls, page.Input, len(page.Members))
		}
		if c.pick == key && (len(page.Rows) != 1 || page.Rows[0].Member != key) {
			t.Fatal("the native owner is missing from the corresponding request row")
		}
		if strings.Contains(c.pick, "limit=1") && len(page.Rows) != 1 {
			t.Fatal("member selection must precede pagination")
		}
	}
	for _, page := range []string{"/api/usage?members=1", requests} {
		if body := get(webHost{}, page, 200); strings.Contains(body, "laptop") || strings.Contains(body, key) {
			t.Fatal("web UI received a DSH identity")
		}
	}
	if csv := get(folderOnly{}, "/api/usage/requests.csv?member="+key, 200); !strings.Contains(csv, "picked") || strings.Contains(csv, "large") {
		t.Fatal("CSV did not follow the member filter")
	}
	// A desktop read must not decorate cached pages for callers that did not opt in.
	if plain := get(folderOnly{}, "/api/usage/requests", 200); strings.Contains(plain, key) || strings.Contains(plain, "laptop") {
		t.Fatal("member data leaked into an ordinary request page")
	}
	// A mapping edited independently of the log must be refreshed as well.
	if _, err := db.Exec("UPDATE user SET username='renamed' WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	if got := get(folderOnly{}, path, 200); !strings.Contains(got, "renamed") || strings.Contains(got, "laptop") {
		t.Fatal("DSH rename missing on refresh")
	}
	if got := get(folderOnly{}, requests+"&member="+key, 200); !strings.Contains(got, "renamed") || strings.Contains(got, "laptop") {
		t.Fatal("member filter lost the original user on rename")
	}
	// A missing database must stay missing and leave the rest of Usage intact.
	empty := t.TempDir()
	t.Setenv("DSH_HOME", empty)
	if got := get(folderOnly{}, path, 200); !strings.Contains(got, `"calls":5`) || strings.Contains(got, "renamed") {
		t.Fatal("stale attribution after changing DSH home")
	}
	if files, err := os.ReadDir(empty); err != nil || len(files) != 0 {
		t.Fatal("created a DSH database or directory")
	}
}
