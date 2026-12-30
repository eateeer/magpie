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

// The viewer keeps the entire share roster, even before a first request,
// and does not send native session IDs or owner IDs to its webview.
func TestUsageShareActivity(t *testing.T) {
	sandboxHome(t)
	root := t.TempDir()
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
	if _, err := db.Exec(`CREATE TABLE user(id TEXT PRIMARY KEY, username TEXT, role TEXT, banned INTEGER);
		CREATE TABLE acp_sessions(native_session_id TEXT, user_id TEXT);
		INSERT INTO user VALUES ('uid-first','first','user',0), ('uid-second','second','user',0),
			('uid-empty','empty','user',0), ('uid-admin','owner','admin',0), ('uid-off','off','user',1);
		INSERT INTO acp_sessions VALUES ('session-one','uid-first'), ('session-two','uid-second'),
			('conflict','uid-first'),('conflict','uid-second');`); err != nil {
		t.Fatal(err)
	}
	// Return the same envelope as the local gateway and include a non-share
	// request using the same session to catch attribution by session alone.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/magpie/concurrency" {
			t.Error("unexpected request")
		}
		w.Write([]byte(`{"object":"concurrency","active":[
			{"agent":"oar","session":"session-one","phase":"slot","started":"2026-01-20T10:25:00Z"},
			{"agent":"oar","session":"session-one","phase":"upstream","model":"live","started":"2026-01-20T10:26:00Z"},
			{"agent":"codex","session":"session-two"},
			{"agent":"oar","session":"conflict"}]}`))
	}))
	defer server.Close()
	old := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	r := usage.Record{Agent: "oar", Time: old, Session: "session-one", NativeSession: "session-two", Provider: "relay", Model: "a", Status: 200, Millis: 700}
	usage.Append(r)
	r.Time = old.Add(time.Hour)
	r.Rejected = true
	usage.Append(r)
	// Guard the private fields and the activity endpoint's cache policy.
	h := http.NewServeMux()
	usageRoutes(h, folderOnly{})
	web := http.NewServeMux()
	usageRoutes(web, webHost{})
	for _, path := range []string{"GET /api/usage/share/activity", "POST /api/usage/share/remark", "GET /api/usage/share/service", "POST /api/usage/share/service"} {
		method, url, _ := strings.Cut(path, " ")
		w := httptest.NewRecorder()
		web.ServeHTTP(w, httptest.NewRequest(method, url, nil))
		if w.Code != 404 {
			t.Fatal("browser host has a native sharing endpoint")
		}
	}
	get := func() map[string]*sharePresence {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/api/usage/share/activity", nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("activity returned %d", w.Code)
		}
		if strings.Contains(w.Body.String(), "session-") || strings.Contains(w.Body.String(), "uid-") || strings.Contains(w.Body.String(), "owner") {
			t.Fatal("private metadata exposed")
		}
		var result shareActivity
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if !result.Available || result.Unmatched != 1 {
			t.Fatal("gateway or unassigned activity missing")
		}
		byName := map[string]*sharePresence{}
		for key, m := range result.Members {
			if key != m.ID || len(key) != 32 {
				t.Fatal("roster and ledger keys disagree")
			}
			byName[m.Name] = m
		}
		return byName
	}
	t.Setenv("MAGPIE_ADDR", strings.TrimPrefix(server.URL, "http://"))
	got := get()
	if len(got) != 3 || got["first"].Active != 2 || got["first"].Queued != 1 || got["first"].Upstream != 1 || got["first"].Model != "live" || got["first"].Started == 0 || got["second"].Active != 0 || got["second"].Last != old.UnixMilli()+700 || got["empty"].Last != 0 {
		t.Fatal("live or historical usage assigned to the wrong member")
	}
	// An edit changes the label in every native read without touching DSH.
	save := func(m *sharePresence, label string, code int) {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"id": m.ID, "name": m.Name, "remark": label})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/api/usage/share/remark", strings.NewReader(string(data))))
		if w.Code != code {
			t.Fatalf("edit returned %d, want %d", w.Code, code)
		}
	}
	save(got["second"], "  Studio  ", 200)
	save(got["empty"], "Spare", 200)
	save(got["first"], strings.Repeat("a", 41), 400)
	for _, path := range []string{"/api/usage/share?period=all", "/api/usage?members=1&period=all", "/api/usage/requests?members=1&period=all"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"remark":"Studio"`) {
			t.Fatalf("missing label on %s", path)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/usage/requests?members=1&period=all", nil))
	if !strings.Contains(w.Body.String(), `"remark":"Spare"`) || strings.Contains(w.Body.String(), `"name":"owner"`) {
		t.Fatal("picker must name members without sessions and exclude the host")
	}
	if get()["empty"].Remark != "Spare" {
		t.Fatal("cannot name a member before a first request")
	}
	save(got["second"], "", 200)
	if get()["second"].Remark != "" {
		t.Fatal("reset did not restore login")
	}
	key := got["empty"].ID
	if key == "" || key == got["first"].ID {
		t.Fatal("member remark keys must be distinct")
	}
	if _, err := db.Exec(`UPDATE user SET id='uid-new' WHERE username='empty'`); err != nil {
		t.Fatal(err)
	}
	save(got["empty"], "Stale", 409)
	if next := get()["empty"]; next.ID == key || next.Remark != "" {
		t.Fatal("a replacement account inherited the previous remark")
	}
}

// A failed read must not be mistaken for zero active requests. In particular,
// no redirect or remote MAGPIE_ADDR may turn this into an external request.
func TestUsageShareGatewayFailures(t *testing.T) {
	for _, addr := range []string{"not-an-address", "192.0.2.1:3425", "example.invalid:3425"} {
		t.Setenv("MAGPIE_ADDR", addr)
		if _, ok := activeShareRequests(t.Context()); ok {
			t.Fatal("accepted a non-local gateway")
		}
	}
	for _, body := range []string{`{}`, `{"object":"concurrency"}`, `{"object":"other","active":[]}`, `not json`, `redirect`, `denied`, `idle`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/magpie/concurrency" {
				t.Error("followed redirect")
			}
			switch body {
			case "redirect":
				http.Redirect(w, r, "/elsewhere", http.StatusFound)
			case "denied":
				w.WriteHeader(http.StatusForbidden)
			case "idle":
				w.Write([]byte(`{"object":"concurrency","active":[]}`))
			default:
				w.Write([]byte(body))
			}
		}))
		t.Setenv("MAGPIE_ADDR", strings.TrimPrefix(server.URL, "http://"))
		_, ok := activeShareRequests(t.Context())
		server.Close()
		if ok != (body == "idle") {
			t.Fatalf("unexpected availability for %s", body)
		}
	}
}

// Direct Codex requests can share a session with older oar calls. A local
// override, another agent, an owner login or an ambiguous mapping cannot.
func TestShareNativeCodex(t *testing.T) {
	sandboxHome(t)
	root := t.TempDir()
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
	if _, err := db.Exec(`CREATE TABLE user(id TEXT PRIMARY KEY, username TEXT, role TEXT, banned INTEGER);
		CREATE TABLE acp_sessions(native_session_id TEXT, user_id TEXT, agent_id TEXT);
		INSERT INTO user VALUES ('u','member','user',0),('a','owner','admin',0);
		INSERT INTO acp_sessions VALUES ('remote','u','codex'),('remote','u','codex'),
		('mixed','u','codex'),('mixed','a','codex'),('local','a','codex'),('wrong','u','pi');`); err != nil {
		t.Fatal(err)
	}
	// Test the same session as delivered by the loopback concurrency reader.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"object":"concurrency","active":[
			{"agent":"codex","session":"remote","phase":"upstream","model":"live"},
			{"agent":"codex","session":"mixed"},{"agent":"codex","session":"wrong"},
			{"agent":"codex","session":"local"}]}`))
	}))
	defer server.Close()
	t.Setenv("MAGPIE_ADDR", strings.TrimPrefix(server.URL, "http://"))
	now := time.Now().Add(-time.Hour).Truncate(time.Second)
	owners := shareOwners(t.Context())
	id := shareIdentity("u", "member", nil).ID
	for i, native := range []string{"remote", "mixed", "wrong", "local", "", "unknown"} {
		r := usage.Record{Agent: "codex", Session: "remote", NativeSession: native, Time: now.Add(time.Duration(i) * time.Minute), Provider: "relay", Model: "m", Status: 200, Input: 7}
		usage.Append(r)
		var row usage.Row
		row.Agent, row.Session, row.NativeSession = r.Agent, r.Session, native
		if key := owners.keyOf(&row); i == 0 && key != id || i != 0 && key != "other" {
			t.Errorf("wrong ledger attribution for case %d", i)
		}
	}
	usage.Append(usage.Record{Agent: "oar", Session: "remote", Time: now.Add(-time.Minute), Provider: "relay", Model: "m", Status: 200, Input: 3})
	if rows := memberBreakdown(t.Context(), usage.All, nil); len(rows) != 1 || rows[0].ID != id || rows[0].Calls != 2 || rows[0].Input != 10 || len(rows[0].Models) != 1 {
		t.Error("native usage missing or unrelated usage counted")
	}
	got := readShareActivity(t.Context(), new(usage.ShareHistory))
	if m := got.Members[id]; !got.Available || got.Unmatched != 0 || m == nil || m.Active != 1 || m.Upstream != 1 || m.Last != now.UnixMilli() {
		t.Error("live or historical native usage missing")
	}
}
