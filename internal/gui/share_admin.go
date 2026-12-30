package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/lazyre"
	"github.com/yetone/magpie/internal/steady"
)

// shareAdmin exists only for the lifetime of one verified child.
type shareAdmin struct {
	ctx         context.Context // Cancel outstanding operations on process exit.
	profile     shareProfile    // Its immutable control and SSH addresses.
	token       string          // Ephemeral loopback authorization, never sent to the webview.
	fingerprint string          // SSH identity from this child's startup banner.
}

// adminClient bypasses system proxies and refuses redirects even to another loopback port.
var adminClient = &http.Client{
	Transport:     &http.Transport{IdleConnTimeout: 15 * time.Second},
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// call only accepts paths built here. Raw errors can contain credentials or paths.
func (a *shareAdmin) call(parent context.Context, method, path string, body, out any) string {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	stop := context.AfterFunc(a.ctx, cancel)
	defer stop()
	if a.ctx.Err() != nil {
		return "busy"
	}
	var data bytes.Buffer
	if body != nil {
		if json.NewEncoder(&data).Encode(body) != nil {
			return "invalid"
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+a.profile.control()+"/api/admin/"+path, &data)
	if err != nil {
		return "invalid"
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := adminClient.Do(req)
	if err != nil {
		return "control"
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return "duplicate"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "control"
	}
	if out != nil && json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out) != nil {
		return "control"
	}
	return ""
}

// remoteMember is the small non-secret subset of the agent-remote user DTO.
type remoteMember struct {
	ID             string   // Used on the host only to address a member.
	Username       string   // Original login.
	Role           string   // Never administer the DSH owner.
	Banned         bool     // Access suspended by either application.
	DisabledAgents []string // Preserve exclusions for unavailable agents.
}

// users excludes the host and accounts without a stable identity.
func (a *shareAdmin) users(ctx context.Context) ([]remoteMember, string) {
	var data struct{ Users []remoteMember }
	if issue := a.call(ctx, "GET", "users", nil, &data); issue != "" {
		return nil, issue
	}
	var members []remoteMember
	for _, u := range data.Users {
		if u.Role == "user" && u.Username != "" && u.ID != "" && u.ID != "." && u.ID != ".." {
			members = append(members, u)
		}
	}
	return members, ""
}

// shareAction is a closed list of desktop commands. Never accept a URL,
// filesystem path, role, or raw database key from the renderer.
type shareAction struct {
	Action         string   // Service or member operation.
	Automatic      *bool    // Explicit change to launch behavior.
	Host           string   // Empty restores DSH's address.
	Port           int      // SSH port override.
	ID             string   // Opaque Usage identifier.
	Name           string   // Login as seen when the editor opened.
	DisabledAgents []string // Full exclusion list, including hidden agents.
}

// shareLogin follows DSH's direct login alphabet.
var shareLogin = lazyre.New(`^[a-zA-Z0-9_-]{2,32}$`)

// invite returns a new password only in the response to creation or reset.
func (a *shareAdmin) invite(name, password string) map[string]any {
	u := url.URL{Scheme: "agent-remote", Host: a.profile.address(), User: url.UserPassword(name, password),
		RawQuery: url.Values{"fp": {a.fingerprint}}.Encode()}
	return map[string]any{"invite": u.String()}
}

// act resolves the current identity again before every mutation. A deleted
// and recreated username must never inherit the old editor's command.
func (a *shareAdmin) act(ctx context.Context, in shareAction) (map[string]any, string) {
	switch in.Action {
	case "agents":
		var list struct {
			Agents []struct {
				ID               string `json:"id"`               // Permission identifier.
				Name             string `json:"name"`             // Display label.
				Installed        bool   `json:"installed"`        // Local availability.
				GloballyDisabled bool   `json:"globallyDisabled"` // Cannot be enabled for one member.
			}
		}
		issue := a.call(ctx, "GET", "agents", nil, &list)
		return map[string]any{"agents": list.Agents}, issue
	case "create":
		if !shareLogin.MatchString(in.Name) || strings.EqualFold(in.Name, "admin") {
			return nil, "invalid"
		}
		password := shareSecret()
		name := strings.ToLower(in.Name)
		body := map[string]any{"username": name, "role": "user", "password": password, "disabledAgents": []string{}}
		if issue := a.call(ctx, "POST", "users", body, nil); issue != "" {
			return nil, issue
		}
		return a.invite(name, password), ""
	}
	users, issue := a.users(ctx)
	if issue != "" {
		return nil, issue
	}
	for _, u := range users {
		if u.Username != in.Name || shareIdentity(u.ID, u.Username, nil).ID != in.ID {
			continue
		}
		path := "users/" + url.PathEscape(u.ID)
		switch in.Action {
		case "enable", "disable":
			return nil, a.call(ctx, "PATCH", path+"/ban", map[string]bool{"banned": in.Action == "disable"}, nil)
		case "delete":
			return nil, a.call(ctx, "DELETE", path, nil, nil)
		case "password":
			password := shareSecret()
			if issue := a.call(ctx, "POST", path+"/password", map[string]string{"password": password}, nil); issue != "" {
				return nil, issue
			}
			return a.invite(u.Username, password), ""
		case "permissions":
			if in.DisabledAgents == nil {
				return nil, "invalid"
			}
			return nil, a.call(ctx, "PUT", path+"/disabled-agents", map[string]any{"disabledAgents": in.DisabledAgents}, nil)
		}
		return nil, "invalid"
	}
	return nil, "changed"
}

// status does no privileged I/O against an externally owned server.
func (h *shareHost) status(ctx context.Context) map[string]any {
	h.mu.Lock()
	o, ok := readShareHostOptions()
	r, failure := h.run, h.failure
	var p shareProfile
	var admin *shareAdmin
	state := "stopped"
	if r != nil {
		p, state, admin = r.shareProfile, r.state, r.admin
	}
	h.mu.Unlock()
	if r == nil {
		var issue string
		p, issue = directProfile(o)
		switch {
		case !ok:
			state = "settings"
		case issue != "":
			state = issue
		case p.occupied():
			state = "occupied"
		case failure != "":
			state = failure
		}
	}
	result := map[string]any{"state": state, "host": p.Host, "port": p.Port, "automatic": o.Automatic, "custom": o.Host != ""}
	if admin != nil {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		users, issue := admin.users(ctx)
		if issue != "" {
			result["issue"] = issue
			return result
		}
		remarks, _ := readShareRemarks()
		members := make([]map[string]any, 0, len(users))
		for _, u := range users {
			m := shareIdentity(u.ID, u.Username, remarks)
			members = append(members, map[string]any{"id": m.ID, "name": m.Name, "remark": m.Remark,
				"banned": u.Banned, "disabledAgents": u.DisabledAgents})
		}
		result["members"] = members
	}
	return result
}

// configure only writes local preferences, never DSH's plugin settings.
func (h *shareHost) configure(in shareAction) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	o, ok := readShareHostOptions()
	if !ok {
		return "settings"
	}
	if in.Action == "automatic" {
		if in.Automatic == nil {
			return "invalid"
		}
		o.Automatic = *in.Automatic
	} else {
		if h.run != nil {
			return "busy"
		}
		if (in.Host != "" || in.Port != 0) && !validDirect(in.Host, in.Port) {
			return "address"
		}
		o.Host, o.Port = in.Host, in.Port
		if _, issue := directProfile(o); issue != "" && o.Host != "" {
			return issue
		}
		h.failure = ""
	}
	b, err := json.Marshal(o)
	if err != nil || os.MkdirAll(filepath.Dir(shareHostOptionsPath()), 0700) != nil || steady.WriteFile(shareHostOptionsPath(), b, 0600) != nil {
		return "settings"
	}
	return ""
}

// action never holds the lifecycle lock over an HTTP request.
func (h *shareHost) action(ctx context.Context, in shareAction) (map[string]any, string) {
	switch in.Action {
	case "start":
		return nil, h.start(false)
	case "stop":
		h.stop(false)
		return nil, ""
	case "automatic", "configure":
		return nil, h.configure(in)
	}
	h.mu.Lock()
	var a *shareAdmin
	if h.run != nil {
		a = h.run.admin
	}
	h.mu.Unlock()
	if a == nil {
		return nil, "busy"
	}
	return a.act(ctx, in)
}

// sharingRoutes is registered only by the native Usage host.
func sharingRoutes(mux *http.ServeMux, h *shareHost) {
	mux.HandleFunc("GET /api/usage/share/service", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, h.status(r.Context()))
	})
	mux.HandleFunc("POST /api/usage/share/service", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var in shareAction
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&in) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out, issue := h.action(r.Context(), in)
		if issue != "" {
			out = map[string]any{"issue": issue}
		}
		if out == nil {
			out = map[string]any{}
		}
		writeJSON(w, out)
	})
}
