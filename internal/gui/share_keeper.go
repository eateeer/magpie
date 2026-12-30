package gui

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/handoff"
	"github.com/yetone/magpie/internal/proc"
)

// ShareKeeperCommand is the internal desktop child that keeps agent-remote's
// process, pipes and SSH connections intact while the gateway changes hands.
const ShareKeeperCommand = "__share-keeper"

// shareLease is held open for the lifetime of a desktop. During a handover
// both desktops hold a lease until the new gateway acknowledges its listener.
type shareLease struct {
	conn   *net.UnixConn // EOF from the keeper signals an unexpected exit.
	socket string        // Private listener, never a TCP or web endpoint.
	secret string        // Per-run capability carried only over local IPC.
}

// shareReady is returned only after authentication and a successful SSH bind.
type shareReady struct {
	Address     string // Reject a changed direct profile during a restart.
	Control     string // Never send the admin token to a different control port.
	Token       string // Existing agent-remote control credential.
	Fingerprint string // Host key pin used for invitations.
}

// launchKeeper creates the socket before starting the child so the first
// connection needs no polling. Neither credential travels on a command line.
func (h *shareHost) launchKeeper(ctx context.Context, r *shareRun) *shareLease {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	dir, err := os.MkdirTemp("/tmp", "magpie-share-")
	if err != nil {
		return nil
	}
	path := filepath.Join(dir, "owner")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		os.Remove(dir)
		return nil
	}
	defer ln.Close()
	file, err := ln.File()
	if err != nil {
		ln.Close()
		os.Remove(dir)
		return nil
	}
	defer file.Close()
	secret := shareSecret()
	cmd := proc.Command(exe, h.keeper)
	cmd.ExtraFiles = []*os.File{file}
	cmd.Stdin = strings.NewReader(secret)
	if cmd.Start() != nil {
		ln.Close()
		os.Remove(dir)
		return nil
	}
	// The child unlinks the socket itself, even after its original parent exits.
	ln.SetUnlinkOnClose(false)
	ln.Close()
	file.Close()
	go func() { _ = cmd.Wait() }()
	return h.acquire(ctx, r, path, secret, 16*time.Second)
}

// acquire waits for the keeper to confirm admission before publishing the
// running state. In particular a failed takeover cannot release the old lease.
func (h *shareHost) acquire(ctx context.Context, r *shareRun, path, secret string, wait time.Duration) *shareLease {
	dial := net.Dialer{Timeout: wait}
	c, err := dial.DialContext(ctx, "unix", path)
	if err != nil {
		return nil
	}
	conn := c.(*net.UnixConn)
	_ = conn.SetDeadline(time.Now().Add(wait))
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var info shareReady
	if json.NewEncoder(conn).Encode(secret) != nil || json.NewDecoder(io.LimitReader(conn, 4096)).Decode(&info) != nil ||
		info.Address != r.address() || info.Control != r.control() || info.Token == "" || info.Fingerprint == "" {
		conn.Close()
		return nil
	}
	_ = conn.SetDeadline(time.Time{})
	lease := &shareLease{conn: conn, socket: path, secret: secret}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !stop() || ctx.Err() != nil {
		conn.Close()
		return nil
	}
	r.lease = lease
	r.state = "running"
	r.admin = &shareAdmin{ctx: ctx, profile: r.shareProfile, token: info.Token, fingerprint: info.Fingerprint}
	return lease
}

// wait releases only this desktop's lease. The last one gets EOF after the
// helper exits, so an immediate Start cannot race the old SSH listener.
func (l *shareLease) wait(ctx context.Context) {
	defer l.conn.Close()
	stop := context.AfterFunc(ctx, func() {
		_ = l.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_ = l.conn.CloseWrite()
	})
	defer stop()
	var b [1]byte
	_, _ = l.conn.Read(b[:])
}

// offerShare adds no persistent state to the handover pointer.
func (h *shareHost) offerShare(meta *handoff.Meta) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.run; r != nil && r.state == "running" && r.lease != nil {
		meta.ShareSocket, meta.ShareSecret = r.lease.socket, r.lease.secret
	}
}

// inheritShare attaches before acknowledging the gateway. A manual start
// survives a restart too, without opting the user into automatic startup.
func (h *shareHost) inheritShare(meta handoff.Meta) bool {
	if h.keeper == "" || meta.ShareSocket == "" || meta.ShareSecret == "" {
		return false
	}
	o, ok := readShareHostOptions()
	if !ok {
		return false
	}
	p, issue := directProfile(o)
	if issue != "" {
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &shareRun{shareProfile: p, cancel: cancel, done: make(chan struct{})}
	if h.acquire(ctx, r, meta.ShareSocket, meta.ShareSecret, 3*time.Second) == nil {
		cancel()
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.run != nil {
		cancel()
		r.lease.conn.Close()
		return false
	}
	h.run, h.failure = r, ""
	go h.supervise(ctx, r)
	return true
}

// RunShareKeeper owns a single direct service. The inherited socket is in a
// private directory and only authenticated desktop connections prolong its life.
func RunShareKeeper() int {
	file := os.NewFile(3, "share")
	if file == nil {
		return 1
	}
	listener, err := net.FileListener(file)
	file.Close()
	if err != nil {
		return 1
	}
	defer listener.Close()
	ln, ok := listener.(*net.UnixListener)
	if !ok {
		return 1
	}
	dir := filepath.Dir(ln.Addr().String())
	if filepath.Dir(dir) != "/tmp" || !strings.HasPrefix(filepath.Base(dir), "magpie-share-") {
		return 1
	}
	ln.SetUnlinkOnClose(true)
	defer func() { ln.Close(); os.Remove(dir) }()
	secret, err := io.ReadAll(io.LimitReader(os.Stdin, 64))
	if err != nil || len(secret) != 32 {
		return 1
	}
	o, valid := readShareHostOptions()
	p, issue := directProfile(o)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !valid || issue != "" || p.preflight(ctx) != "" {
		return 1
	}
	// Never start sharing without a desktop, even if its launch was cancelled.
	_ = ln.SetDeadline(time.Now().Add(5 * time.Second))
	first := acceptShareOwner(ln, string(secret))
	if first == nil {
		return 1
	}
	defer first.Close()
	_ = ln.SetDeadline(time.Time{})
	r := &shareRun{shareProfile: p, ready: make(chan *shareAdmin, 1)}
	var host shareHost
	done := make(chan struct{})
	go func() { host.serve(ctx, r); close(done) }()
	defer func() { cancel(); <-done }()
	select {
	case <-done:
		return 1
	case admin := <-r.ready:
		info := shareReady{p.address(), p.control(), admin.token, admin.fingerprint}
		keepShareOwners(ln, first, string(secret), info, done)
		return 0
	}
}

// acceptShareOwner bounds every handshake, including a stale or invalid peer.
func acceptShareOwner(ln *net.UnixListener, secret string) *net.UnixConn {
	for {
		conn, err := ln.AcceptUnix()
		if err != nil {
			return nil
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var key string
		if json.NewDecoder(io.LimitReader(conn, 128)).Decode(&key) == nil && key == secret {
			_ = conn.SetReadDeadline(time.Time{})
			return conn
		}
		conn.Close()
	}
}

// keepShareOwners serializes arrivals and releases. Count a successor before
// acknowledging it, and leave the final connection open through child shutdown.
func keepShareOwners(ln *net.UnixListener, first *net.UnixConn, secret string, info shareReady, done <-chan struct{}) {
	joins, leaves := make(chan *net.UnixConn), make(chan *net.UnixConn)
	go func() {
		for {
			c := acceptShareOwner(ln, secret)
			select {
			case joins <- c:
			case <-done:
				if c != nil {
					c.Close()
				}
				return
			}
			if c == nil {
				return
			}
		}
	}()
	owners := 0
	// Each owner sends EOF when it quits or hands off, also on a crash.
	add := func(c *net.UnixConn) {
		owners++
		go func() {
			_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			if json.NewEncoder(c).Encode(info) == nil {
				var b [1]byte
				_, _ = c.Read(b[:])
			}
			select {
			case leaves <- c:
			case <-done:
				c.Close()
			}
		}()
	}
	add(first)
	for {
		select {
		case <-done:
			return
		case c := <-joins:
			if c == nil {
				return
			}
			add(c)
		case c := <-leaves:
			owners--
			if owners == 0 {
				return
			}
			c.Close()
		}
	}
}
