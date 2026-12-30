package gui

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/sqlitedb"
	"github.com/yetone/magpie/internal/usage"
)

// shareRoot keeps the native host and both Usage readers on one DSH profile.
func shareRoot() string {
	root := appdir.Getenv("DSH_HOME")
	if root == "" {
		home, err := appdir.Home()
		if err != nil {
			return ""
		}
		root = filepath.Join(home, ".dsh")
	}
	if !filepath.IsAbs(root) {
		return ""
	}
	return filepath.Clean(root)
}

// openShareDB opens the local DSH session index without creating or changing it.
func openShareDB() (*sql.DB, func()) {
	root := shareRoot()
	if root == "" {
		return nil, nil
	}
	path := filepath.Join(root, "agent-remote", "server.db")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	wal := sqlitedb.WALState(path)
	// Do not copy a private DSH database to recover an orphaned WAL.
	if wal.WAL && !wal.SHM {
		return nil, nil
	}
	db, done, err := sqlitedb.OpenReadOnly(path, wal)
	if err != nil {
		return nil, nil
	}
	return db, done
}

// shareOwners reads only the DSH join keys and display names. A database
// missing, locked or from an incompatible version leaves every ID unmatched.
func shareOwners(ctx context.Context) shareIndex {
	db, done := openShareDB()
	if db == nil {
		return nil
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	remarks, _ := readShareRemarks()
	return readShareOwners(ctx, db, remarks)
}

// readShareOwners only accepts sessions with a single known owner.
func readShareOwners(ctx context.Context, db *sql.DB, remarks map[string]string) shareIndex {
	// Duplicate sessions owned by one member are fine. A second owner,
	// including a deleted one, makes attribution unsafe.
	// Older DSH databases have no agent metadata. Keep their oar history
	// without guessing whether an ordinary Codex conversation belongs to DSH.
	codex := "0"
	var supported bool
	if db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('acp_sessions') WHERE name='agent_id')
		AND EXISTS(SELECT 1 FROM pragma_table_info('user') WHERE name='role')`).Scan(&supported) == nil && supported {
		codex = "MIN(CASE WHEN s.agent_id='codex' AND u.role='user' THEN 1 ELSE 0 END)"
	}
	rows, err := db.QueryContext(ctx, `SELECT s.native_session_id, MIN(u.id), MIN(u.username), `+codex+`
		FROM acp_sessions s LEFT JOIN user u ON u.id = s.user_id
		WHERE s.native_session_id <> ''
		GROUP BY s.native_session_id
		HAVING COUNT(DISTINCT s.user_id) = 1 AND COUNT(u.username) = COUNT(*)
			AND MIN(u.username) <> ''`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	owners := shareIndex{}
	for rows.Next() {
		var session, id, name string
		var direct bool
		if rows.Scan(&session, &id, &name, &direct) != nil {
			return nil
		}
		owner := shareIdentity(id, name, remarks)
		owner.codex = direct
		owners[session] = owner
	}
	if rows.Err() != nil {
		return nil
	}
	return owners
}

// shareIdentity keeps renamed logins attached to their original account.
// Only an opaque key travels between the local picker and the ledger.
func shareIdentity(id, name string, remarks map[string]string) shareOwner {
	key := sha256.Sum256([]byte(id))
	token := hex.EncodeToString(key[:16])
	return shareOwner{ID: token, Name: name, Remark: remarks[token]}
}

// shareOwner is the stable local choice for one DSH member, even after a rename.
type shareOwner struct {
	codex  bool   // All matching DSH sessions belong to a member running Codex.
	ID     string `json:"id"`               // Opaque selection key used by the two Usage views.
	Name   string `json:"name"`             // Current DSH login.
	Remark string `json:"remark,omitempty"` // Local display label, never used to join requests.
}

// shareIndex contains only unambiguous native session mappings.
type shareIndex map[string]shareOwner

// sharePicker joins the local roster to historical owners without creating
// synthetic session IDs for people who have never made a request.
type sharePicker struct {
	shareIndex                           // Session attribution for decorating request rows.
	roster     map[string]*sharePresence // All registered member logins.
}

// choices keeps the picker stable across changes of period, provider or page.
func (p sharePicker) choices() []shareOwner {
	seen := map[string]bool{}
	var list []shareOwner
	for id, member := range p.roster {
		list = append(list, member.shareOwner)
		seen[id] = true
	}
	for _, owner := range p.shareIndex {
		if !seen[owner.ID] {
			list = append(list, owner)
			seen[owner.ID] = true
		}
	}
	slices.SortFunc(list, func(a, b shareOwner) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	return list
}

// memberOf resolves ownership after counting so a late DSH link fixes history.
func (idx shareIndex) memberOf(key usage.ShareSession) shareOwner {
	owner, ok := idx[key.Session]
	if key.Codex && !owner.codex {
		return shareOwner{ID: "other"}
	}
	if ok {
		return owner
	}
	return shareOwner{ID: "unmatched"}
}

// keyOf uses the same session precedence as SessionModels. A call from an
// unrelated agent never inherits the owner of an identical session string.
func (idx shareIndex) keyOf(row *usage.Row) string {
	key, ok := usage.SharedSession(row.Agent, row.NativeSession, row.Session)
	if !ok || row.Source == "log" {
		return "other"
	}
	return idx.memberOf(key).ID
}

// usageSelection combines the real session (DSH) and the effective session
// (labels) before pagination, charting or CSV export. Ordinary unfiltered
// reads keep the indexed fast path. An obsolete key never means all users.
func usageSelection(w Windows, r *http.Request, list bool) (usage.In, sharePicker) {
	q := r.URL.Query()
	label := labelPick(q.Get("label"))
	var owners shareIndex
	var options sharePicker
	key := q.Get("member")
	web := isWeb(w)
	if !web && (key != "" || list && q.Get("members") == "1") {
		if list {
			options.roster, owners = shareRoster(r.Context(), true)
			options.shareIndex = owners
		} else {
			owners = shareOwners(r.Context())
		}
	}
	if key == "" && label == nil {
		return nil, options
	}
	return func(row *usage.Row) bool {
		if label != nil && (row.Session == "" || !label(row.Agent, row.Session)) {
			return false
		}
		if key == "" {
			return true
		}
		return !web && owners.keyOf(row) == key
	}, options
}

// shareUsage is a local breakdown of shared requests. The UI gets neither
// native session IDs nor DSH credentials. A blank name means unmatched.
type shareUsage struct {
	ID         string        `json:"id,omitempty"`     // Only member rows link to the Requests tab.
	Name       string        `json:"name"`             // Member on a top-level row, model on a child.
	Remark     string        `json:"remark,omitempty"` // Member rows only, never a model name.
	Calls      int           `json:"calls"`            // Final attempts, including canceled requests.
	Input      int           `json:"input"`            // Uncached prompt tokens.
	Output     int           `json:"output"`           // Includes reasoning once.
	CacheRead  int           `json:"cache_read"`       // Counted when the panel includes cached tokens.
	CacheWrite int           `json:"cache_write"`      // Includes long-lived cache writes.
	Models     []*shareUsage `json:"models,omitempty"` // One entry per served model.
}

// add folds one conversation's contribution into a member or a model.
func (g *shareUsage) add(t usage.Totals) {
	g.Calls += t.Calls
	g.Input += t.Input
	g.Output += t.Output
	g.CacheRead += t.CacheRead
	g.CacheWrite += t.CacheWrite
}

// shareRank keeps unknowns last and breaks ties deterministically.
func shareRank(a, b *shareUsage) int {
	if (a.Name == "") != (b.Name == "") {
		if a.Name == "" {
			return 1
		}
		return -1
	}
	return cmp.Or(cmp.Compare(b.Input+b.Output, a.Input+a.Output), cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Name, b.Name))
}

// memberBreakdown resolves names after counting. A DSH rename or a newly linked session
// takes effect on refresh even when the usage log did not change.
func memberBreakdown(ctx context.Context, period usage.Period, zone *time.Location) []*shareUsage {
	groups := usage.SessionModels(period, zone)
	if len(groups) == 0 {
		return []*shareUsage{}
	}
	owners := shareOwners(ctx)
	members := []*shareUsage{}
	byID := map[string]*shareUsage{}
	byModel := map[[2]string]*shareUsage{}
	for key, counts := range groups {
		owner := owners.memberOf(key.ShareSession)
		if owner.ID == "other" {
			continue
		}
		member := byID[owner.ID]
		if member == nil {
			member = &shareUsage{Name: owner.Name, ID: owner.ID, Remark: owner.Remark}
			byID[owner.ID] = member
			members = append(members, member)
		}
		member.add(counts)
		pair := [2]string{owner.ID, key.Model}
		model := byModel[pair]
		if model == nil {
			model = &shareUsage{Name: key.Model}
			byModel[pair] = model
			member.Models = append(member.Models, model)
		}
		model.add(counts)
	}
	slices.SortFunc(members, shareRank)
	for _, m := range members {
		slices.SortFunc(m.Models, shareRank)
	}
	return members
}
