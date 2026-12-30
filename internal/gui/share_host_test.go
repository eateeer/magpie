package gui

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/handoff"
	"github.com/yetone/magpie/internal/proc"
)

// TestSharingControl guards the native admin boundary independently of the helper version.
func TestSharingControl(t *testing.T) {
	sandboxHome(t)
	ctx := t.Context()
	const secret = "local-bearer"
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			t.Error("missing control token")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /api/admin/users":
			ioBody := `{"users":[{"id":"account-id","username":"friend","role":"user","banned":true},{"id":"owner-id","username":"boss","role":"admin"}]}`
			w.Write([]byte(ioBody))
		case "PATCH /api/admin/users/account-id/ban":
			writes.Add(1)
			w.Write([]byte(`{}`))
		default:
			t.Error("unexpected control command")
		}
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	a := &shareAdmin{ctx: ctx, profile: shareProfile{web: port}, token: secret}
	h := &shareHost{run: &shareRun{state: "running", admin: a}}
	m := http.NewServeMux()
	sharingRoutes(m, h)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/api/usage/share/service", nil))
	out := w.Body.String()
	if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(out, secret) || strings.Contains(out, "account-id") || strings.Contains(out, "boss") || !strings.Contains(out, `"banned":true`) {
		t.Fatal("private control metadata or missing member")
	}
	in := shareAction{Action: "enable", Name: "friend", ID: shareIdentity("account-id", "friend", nil).ID}
	if _, issue := h.action(ctx, in); issue != "" {
		t.Fatal(issue)
	}
	in.Name = "old-login"
	if _, issue := h.action(ctx, in); issue != "changed" {
		t.Fatal("accepted stale login")
	}
	in.ID, in.Name = shareIdentity("owner-id", "boss", nil).ID, "boss"
	if _, issue := h.action(ctx, in); issue != "changed" || writes.Load() != 1 {
		t.Fatal("accepted admin account")
	}
}

// TestSharingPreferences checks that reading DSH cannot opt a user in or expose a wildcard listener.
func TestSharingPreferences(t *testing.T) {
	root := sandboxHome(t)
	t.Setenv("DSH_HOME", root)
	var h shareHost
	if issue := h.start(true); issue != "" || h.managed() {
		t.Fatal("unexpected auto-start")
	}
	if issue := h.start(false); issue != "missing" {
		t.Fatal("missing profile accepted")
	}
	if issue := h.configure(shareAction{Action: "configure", Host: "0.0.0.0", Port: 2222}); issue != "address" {
		t.Fatal("wildcard accepted")
	}
	if _, err := os.Stat(filepath.Join(root, "agent-remote")); !os.IsNotExist(err) {
		t.Fatal("created a DSH profile")
	}
	h.stop(true)
	if issue := h.start(false); issue != "busy" {
		t.Fatal("launch during shutdown")
	}
}

// TestSharingOriginalKey rejects a partial DSH profile before the helper can
// generate a new host key, even if it already contains an administrator.
func TestSharingOriginalKey(t *testing.T) {
	root := sandboxHome(t)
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
	if _, err := db.Exec(`CREATE TABLE user(role TEXT);
		INSERT INTO user VALUES ('admin');
		CREATE TABLE server_settings(ssh_host_private_key_pem TEXT);
		INSERT INTO server_settings VALUES ('  ')`); err != nil {
		t.Fatal(err)
	}
	// Let the OS choose unused ports for the preflight checks.
	p := shareProfile{Host: "127.0.0.1", web: "0"}
	if issue := p.preflight(t.Context()); issue != "database" {
		t.Fatal("allowed a profile with no original host key", issue)
	}
	if _, err := db.Exec("UPDATE server_settings SET ssh_host_private_key_pem='existing'"); err != nil {
		t.Fatal(err)
	}
	if issue := p.preflight(t.Context()); issue != "" {
		t.Fatal("profile was not recovered", issue)
	}
}

// TestSharingDirect is opt-in. It creates an isolated DSH-style installation,
// enrolls a friend, then reconnects to Magpie with the original password and pin.
func TestSharingDirect(t *testing.T) {
	bin := os.Getenv("MAGPIE_TEST_AGENT_REMOTE")
	if !filepath.IsAbs(bin) {
		t.Skip("set MAGPIE_TEST_AGENT_REMOTE to an installed agent-remote")
	}
	root := sandboxHome(t)
	t.Setenv("DSH_HOME", root)
	t.Setenv("PATH", "/usr/bin:/bin")
	dir := filepath.Join(root, "agent-remote")
	cache := filepath.Join(root, "cache", "agent-remote", "0.2.2")
	for _, d := range []string{cache, filepath.Join(dir, "data")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(bin, filepath.Join(cache, "agent-remote")); err != nil {
		t.Fatal(err)
	}
	bind := func() net.Listener {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	web, ssh := bind(), bind()
	wp, sp := web.Addr().(*net.TCPAddr).Port, ssh.Addr().(*net.TCPAddr).Port
	settings, _ := json.Marshal(map[string]any{"binaryVersion": "0.2.2", "localServer": map[string]any{"baseIp": "127.0.0.1", "sshPort": sp, "webPort": wp}})
	path := filepath.Join(dir, "plugin-settings.json")
	if err := os.WriteFile(path, settings, 0600); err != nil {
		t.Fatal(err)
	}
	web.Close()
	ssh.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	seed := &shareAdmin{ctx: ctx, profile: shareProfile{Host: "127.0.0.1", Port: sp, web: strconv.Itoa(wp)}, token: shareSecret()}
	child := proc.CommandContext(ctx, bin, "serve", "--db", filepath.Join(dir, "server.db"), "--data-dir", filepath.Join(dir, "data"), "--web-host", "127.0.0.1", "--web-port", seed.profile.web, "--ssh-host", "127.0.0.1", "--ssh-port", strconv.Itoa(sp))
	child.Dir = dir
	child.Env = append(os.Environ(), "AGENT_REMOTE_ADMIN_PASSWORD="+shareSecret(), "AGENT_REMOTE_CONTROL_TOKEN="+seed.token)
	ready := make(chan string, 1)
	child.Stdout = &shareBanner{ready: ready}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			child.Process.Kill()
			child.Wait()
		}
	}()
	select {
	case seed.fingerprint = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("fixture did not start")
	}
	added, issue := seed.act(ctx, shareAction{Action: "create", Name: "Friend"})
	if issue != "" {
		t.Fatal("fixture enrollment", issue)
	}
	invite, err := url.Parse(added["invite"].(string))
	if err != nil || invite.Query().Get("fp") != seed.fingerprint || invite.Scheme != "agent-remote" {
		t.Fatal("invalid DSH invite")
	}
	password, _ := invite.User.Password()
	login := func(password string) bool {
		cmd := proc.CommandContext(ctx, bin, "remote-agents", "--host", invite.Host, "--user", invite.User.Username(), "--password-stdin", "--fingerprint", seed.fingerprint, "--json")
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(password + "\n")
		return cmd.Run() == nil
	}
	if !login(password) {
		t.Fatal("fixture login failed")
	}
	h := &shareHost{}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		h.keeper = "-test.run=^TestShareKeeperChild$"
		t.Setenv("MAGPIE_TEST_SHARE_CHILD", "1")
	}
	defer h.stop(true)
	if h.status(ctx)["state"] != "occupied" {
		t.Fatal("DSH not detected")
	}
	if h.start(false) != "" {
		t.Fatal("invalid DSH configuration")
	}
	wait := func(state string) {
		t.Helper()
		for range 120 {
			if h.status(ctx)["state"] == state {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("want %s, got %s", state, h.status(ctx)["state"])
	}
	for h.managed() && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if !login(password) {
		t.Fatal("interrupted external service")
	}
	child.Process.Signal(os.Interrupt)
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	on := true
	if issue := h.configure(shareAction{Action: "automatic", Automatic: &on}); issue != "" {
		t.Fatal("configure", issue)
	}
	if issue := h.start(true); issue != "" {
		t.Fatal("auto-start failed", issue)
	}
	wait("running")
	if !login(password) {
		t.Fatal("original password or fingerprint was lost")
	}
	// Keep a real SSH connection open across two consecutive handovers.
	if h.keeper != "" {
		peer, err := net.DialTimeout("tcp", invite.Host, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		peer.SetReadDeadline(time.Now().Add(3 * time.Second))
		reader := bufio.NewReader(peer)
		if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "SSH-") {
			t.Fatal("no SSH greeting")
		}
		for range 2 {
			var meta handoff.Meta
			h.offerShare(&meta)
			next := &shareHost{keeper: h.keeper}
			defer next.stop(true)
			bad := meta
			bad.ShareSecret = shareSecret()
			if next.inheritShare(bad) || !next.inheritShare(meta) {
				t.Fatal("lease validation failed")
			}
			h.stop(true)
			h = next
			if !login(password) {
				t.Fatal("login lost across restart")
			}
		}
		// The original socket must still negotiate keys with the same server.
		peer.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := peer.Write([]byte("SSH-2.0-magpie-test\r\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := reader.ReadByte(); err != nil {
			t.Fatal("original SSH connection closed during restart")
		}
	}
	members := h.status(ctx)["members"].([]map[string]any)
	if len(members) != 1 || members[0]["name"] != "friend" {
		t.Fatal("missing original member")
	}
	in := shareAction{ID: members[0]["id"].(string), Name: "friend", DisabledAgents: []string{"claude"}}
	act := func(action string) map[string]any {
		t.Helper()
		in.Action = action
		out, issue := h.action(ctx, in)
		if issue != "" {
			t.Fatal(action, issue)
		}
		return out
	}
	act("agents")
	act("permissions")
	act("disable")
	if login(password) {
		t.Fatal("banned member signed in")
	}
	act("enable")
	if !login(password) {
		t.Fatal("reactivation changed login")
	}
	reset, _ := url.Parse(act("password")["invite"].(string))
	newPassword, _ := reset.User.Password()
	if login(password) || !login(newPassword) {
		t.Fatal("password rotation failed")
	}
	act("delete")
	if login(newPassword) {
		t.Fatal("deleted member signed in")
	}
	h.stop(false)
	wait("stopped")
	if b, _ := os.ReadFile(path); string(b) != string(settings) {
		t.Fatal("modified plugin settings")
	}
}

// TestShareKeeperChild reuses the test executable for the keeper process.
func TestShareKeeperChild(t *testing.T) {
	if os.Getenv("MAGPIE_TEST_SHARE_CHILD") != "1" {
		t.Skip("subprocess only")
	}
	os.Exit(RunShareKeeper())
}
