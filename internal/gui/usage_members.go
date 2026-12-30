package gui

import (
	"cmp"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/sqlitedb"
	"github.com/yetone/magpie/internal/usage"
)

// openShareDB opens the local DSH session index without creating or changing it.
func openShareDB() (*sql.DB, func()) {
	root := appdir.Getenv("DSH_HOME")
	if root == "" {
		home, err := appdir.Home()
		if err != nil {
			return nil, nil
		}
		root = filepath.Join(home, ".dsh")
	}
	if !filepath.IsAbs(root) {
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
func shareOwners(ctx context.Context) map[string]string {
	db, done := openShareDB()
	if db == nil {
		return nil
	}
	defer done()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	return readShareOwners(ctx, db)
}

// readShareOwners only accepts sessions with a single known owner.
func readShareOwners(ctx context.Context, db *sql.DB) map[string]string {
	// Duplicate sessions owned by one member are fine. A second owner,
	// including a deleted one, makes attribution unsafe.
	rows, err := db.QueryContext(ctx, `SELECT s.native_session_id, MIN(u.username)
		FROM acp_sessions s LEFT JOIN user u ON u.id = s.user_id
		WHERE s.native_session_id <> ''
		GROUP BY s.native_session_id
		HAVING COUNT(DISTINCT s.user_id) = 1 AND COUNT(u.username) = COUNT(*)
			AND MIN(u.username) <> ''`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	owners := map[string]string{}
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) != nil {
			return nil
		}
		owners[id] = name
	}
	if rows.Err() != nil {
		return nil
	}
	return owners
}

// shareUsage is a local breakdown of the oar row. The UI gets neither
// native session IDs nor DSH credentials. A blank name means unmatched.
type shareUsage struct {
	Name       string        `json:"name"`             // Member on a top-level row, model on a child.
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
	groups := usage.SessionModels("oar", period, zone)
	if len(groups) == 0 {
		return []*shareUsage{}
	}
	owners := shareOwners(ctx)
	var members []*shareUsage
	byName := map[string]*shareUsage{}
	byModel := map[[2]string]*shareUsage{}
	for key, counts := range groups {
		name := owners[key.Session]
		member := byName[name]
		if member == nil {
			member = &shareUsage{Name: name}
			byName[name] = member
			members = append(members, member)
		}
		member.add(counts)
		pair := [2]string{name, key.Model}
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
