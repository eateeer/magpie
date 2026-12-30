package gui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/lazyre"
	"github.com/yetone/magpie/internal/proc"
	"github.com/yetone/magpie/internal/steady"
)

// desktopSharing belongs to the primary desktop, never to a web host or a tray view.
var desktopSharing shareHost

// shareHostOptions is local to Magpie. An empty address follows DSH on each launch.
type shareHostOptions struct {
	Automatic bool   `json:"automatic"`      // Explicit consent to start with the desktop.
	Host      string `json:"host,omitempty"` // Optional direct address override.
	Port      int    `json:"port,omitempty"` // Only set together with Host.
}

// shareHostOptionsPath keeps launch preferences out of DSH's plugin settings.
func shareHostOptionsPath() string { return filepath.Join(appdir.Config(), "share-host.json") }

// readShareHostOptions fails closed on an unreadable preference file.
func readShareHostOptions() (o shareHostOptions, ok bool) {
	b, err := steady.ReadFile(shareHostOptionsPath())
	if os.IsNotExist(err) {
		return o, true
	}
	if err != nil || json.Unmarshal(b, &o) != nil {
		return shareHostOptions{}, false
	}
	return o, true
}

// shareProfile contains only the existing direct listener and local paths.
// DSH invitations, stored passwords and device keys are never imported.
type shareProfile struct {
	dir    string // DSH's database and workspaces.
	binary string // Cached agent-remote matching the plugin.
	web    string // Loopback control port.
	Host   string `json:"host"` // Direct SSH bind address.
	Port   int    `json:"port"` // Direct SSH port.
}

// shareVersion restricts the cache lookup to one version directory.
var shareVersion = lazyre.New(`^[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.-]+)?$`)

// validDirect excludes wildcard, multicast and public addresses from LAN sharing.
func validDirect(host string, port int) bool {
	ip := net.ParseIP(host)
	return (ip.IsPrivate() || ip.IsLoopback()) && port > 0 && port <= 65535
}

// directProfile resolves the same files as DSH without provisioning a new server.
func directProfile(o shareHostOptions) (shareProfile, string) {
	var p shareProfile
	root := shareRoot()
	if root == "" {
		return p, "missing"
	}
	p.dir = filepath.Join(root, "agent-remote")
	var cfg struct {
		BinaryVersion string // Installed plugin release.
		LocalServer   struct {
			BaseIP  string // Direct network selected in DSH.
			SSHPort int    // Port saved by friends.
			WebPort int    // Shared with DSH even if the SSH address is overridden.
		}
	}
	b, err := os.ReadFile(filepath.Join(p.dir, "plugin-settings.json"))
	if err != nil || json.Unmarshal(b, &cfg) != nil || !shareVersion.MatchString(cfg.BinaryVersion) {
		return p, "missing"
	}
	s := cfg.LocalServer
	p.Host, p.Port, p.web = s.BaseIP, s.SSHPort, strconv.Itoa(s.WebPort)
	if o.Host != "" {
		p.Host, p.Port = o.Host, o.Port
	}
	p.binary = filepath.Join(root, "cache", "agent-remote", cfg.BinaryVersion, "agent-remote")
	if runtime.GOOS == "windows" {
		p.binary += ".exe"
	}
	for _, path := range []string{p.binary, filepath.Join(p.dir, "server.db")} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return p, "missing"
		}
	}
	if s.WebPort <= 0 || s.WebPort > 65535 {
		return p, "missing"
	}
	if !validDirect(p.Host, p.Port) || p.Port == s.WebPort {
		return p, "address"
	}
	return p, ""
}

// address is shared by the copy button and the DSH invitation.
func (p shareProfile) address() string { return net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) }

// control is fixed to loopback, independently of the SSH address.
func (p shareProfile) control() string { return net.JoinHostPort("127.0.0.1", p.web) }

// occupied probes the control listener without sending it any credentials.
func (p shareProfile) occupied() bool {
	c, err := net.DialTimeout("tcp", p.control(), 150*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// preflight also checks the host key exists so a broken migration cannot
// silently enroll a different server at a friend's trusted address.
func (p shareProfile) preflight(ctx context.Context) string {
	for _, addr := range []string{p.control(), p.address()} {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return "conflict"
		}
		l.Close()
	}
	db, done := openShareDB()
	if db == nil {
		return "database"
	}
	defer done()
	var ready int
	if db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_settings WHERE length(trim(ssh_host_private_key_pem))>0)
		AND EXISTS(SELECT 1 FROM user WHERE role='admin')`).Scan(&ready) != nil || ready != 1 {
		return "database"
	}
	return ""
}

// shareHost serializes lifecycle changes. Only the supervisor reaps its child.
type shareHost struct {
	keeper  string     // Internal command on desktops supporting live handover.
	mu      sync.Mutex // Protects the live generation and settings changes.
	run     *shareRun  // Nil when Magpie owns no child.
	failure string     // Last actionable start error, never raw subprocess output.
	closed  bool       // Rejects a late startup event after shutdown.
}

// shareRun spans restarts but each successful child gets a fresh control token.
type shareRun struct {
	lease        *shareLease        // This desktop's attachment to a surviving share.
	ready        chan *shareAdmin   // Startup notification inside the keeper only.
	shareProfile                    // Fixed binding for this run.
	cancel       context.CancelFunc // Stops a launch, child or backoff.
	done         chan struct{}      // Closed after the child has exited.
	state        string             // Starting, running, restarting or stopping.
	admin        *shareAdmin        // Published only after both listeners are ready.
}

// managed determines whether quitting would interrupt sharing.
func (h *shareHost) managed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.run != nil
}

// start never adopts or terminates a process launched by DSH.
func (h *shareHost) start(automatic bool) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.run != nil {
		return "busy"
	}
	o, ok := readShareHostOptions()
	if !ok {
		return "settings"
	}
	if automatic && !o.Automatic {
		return ""
	}
	p, issue := directProfile(o)
	if issue != "" {
		return issue
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &shareRun{shareProfile: p, cancel: cancel, done: make(chan struct{}), state: "starting"}
	h.run, h.failure = r, ""
	go h.supervise(ctx, r)
	return ""
}

// stop waits for the ports to be released before returning to the desktop.
func (h *shareHost) stop(shutdown bool) {
	h.mu.Lock()
	h.closed = h.closed || shutdown
	r := h.run
	if r != nil {
		r.state, r.admin = "stopping", nil
		r.cancel()
	}
	h.mu.Unlock()
	if r != nil {
		<-r.done
	}
}

// supervise bounds recovery attempts after an unexpected exit. Configuration
// errors or a listener newly owned by DSH require an explicit retry.
func (h *shareHost) supervise(ctx context.Context, r *shareRun) {
	defer r.cancel()
	var issue string
	for attempt := 0; ctx.Err() == nil; attempt++ {
		started := time.Now()
		// An inherited service already owns both ports. Only new launches
		// should check for another application using the DSH profile.
		lease := r.lease
		if lease == nil {
			if issue = r.preflight(ctx); issue != "" {
				break
			}
			if h.keeper != "" {
				lease = h.launchKeeper(ctx, r)
				if lease == nil {
					issue = "failed"
					break
				}
			}
		}
		if lease != nil {
			lease.wait(ctx)
		} else {
			issue = h.serve(ctx, r)
		}
		if ctx.Err() != nil || issue != "" {
			break
		}
		if time.Since(started) > time.Minute {
			attempt = 0
		}
		if attempt >= 3 {
			issue = "failed"
			break
		}
		h.mu.Lock()
		if ctx.Err() == nil {
			r.state, r.admin, r.lease = "restarting", nil, nil
		}
		h.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second << attempt):
		}
	}
	h.mu.Lock()
	if ctx.Err() != nil {
		issue = ""
	}
	h.run, h.failure = nil, issue
	close(r.done)
	h.mu.Unlock()
}

// shareSecret generates independent URL-safe control and initial login secrets.
func shareSecret() string {
	var b [24]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// shareBanner consumes only the startup banner. Never forward helper logs to the UI.
type shareBanner struct {
	buf   []byte      // Bounded prefix in case a release changes its output.
	ready chan string // One host fingerprint, then no more output is retained.
}

// Write waits for the SSH banner emitted after the control server binds.
func (s *shareBanner) Write(b []byte) (int, error) {
	if s.ready != nil {
		s.buf = append(s.buf, b[:min(len(b), 16384-len(s.buf))]...)
		if _, rest, ok := bytes.Cut(s.buf, []byte("SSH ACP gateway listening on ")); ok {
			if _, tail, ok := bytes.Cut(rest, []byte("(fingerprint: ")); ok {
				if fp, _, ok := bytes.Cut(tail, []byte(")")); ok {
					s.ready <- string(fp)
					s.ready, s.buf = nil, nil
				}
			}
		}
	}
	return len(b), nil
}

// serve returns an empty issue only after a fully started server exits.
func (h *shareHost) serve(parent context.Context, r *shareRun) string {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	token := shareSecret()
	cmd := proc.CommandContext(ctx, r.binary, "serve", "--db", filepath.Join(r.dir, "server.db"),
		"--data-dir", filepath.Join(r.dir, "data"), "--web-host", "127.0.0.1", "--web-port", r.web,
		"--ssh-host", r.Host, "--ssh-port", strconv.Itoa(r.Port))
	cmd.Dir = r.dir
	for _, pair := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(pair), "AGENT_REMOTE_") {
			cmd.Env = append(cmd.Env, pair)
		}
	}
	cmd.Env = append(cmd.Env, "AGENT_REMOTE_CONTROL_TOKEN="+token, "AGENT_REMOTE_DIRECT_PORT="+strconv.Itoa(r.Port))
	ready := make(chan string, 1)
	cmd.Stdout = &shareBanner{ready: ready}
	if runtime.GOOS != "windows" {
		// Let agent-remote close SQLite and its SSH sessions before the kill deadline.
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = 3 * time.Second
	}
	if cmd.Start() != nil {
		return "failed"
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); cancel(); close(exited) }()
	select {
	case <-time.After(12 * time.Second):
		cancel()
	case <-ctx.Done():
	case fp := <-ready:
		h.mu.Lock()
		if ctx.Err() == nil {
			r.state = "running"
			r.admin = &shareAdmin{ctx: ctx, profile: r.shareProfile, token: token, fingerprint: fp}
			if r.ready != nil {
				r.ready <- r.admin
			}
		}
		h.mu.Unlock()
		<-exited
		return ""
	}
	<-exited
	return "failed"
}
