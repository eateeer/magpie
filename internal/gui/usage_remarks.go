package gui

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/yetone/magpie/internal/appdir"
	"github.com/yetone/magpie/internal/steady"
)

// shareRemarkMu serializes edits from native views without locking activity reads.
var shareRemarkMu sync.Mutex

// shareRemarkPath keeps personal labels separate from DSH, the log and synced settings.
func shareRemarkPath() string { return filepath.Join(appdir.Config(), "share-remarks.json") }

// readShareRemarks lets readers fall back to logins, but keeps a bad file intact on edit.
func readShareRemarks() (map[string]string, error) {
	b, err := steady.ReadFile(shareRemarkPath())
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var labels map[string]string
	if err := json.Unmarshal(b, &labels); err != nil {
		return nil, err
	}
	if labels == nil {
		return nil, os.ErrInvalid
	}
	return labels, nil
}

// saveShareRemark rejects a stale editor if DSH replaced or renamed an
// account. A reset is explicit, so an omitted field cannot erase a label.
func saveShareRemark(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		ID     string  // Opaque ID at the time the editor opened.
		Name   string  // Original login to check for changes.
		Remark *string // Empty restores the login.
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil || in.Remark == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	label := strings.TrimSpace(*in.Remark)
	if utf8.RuneCountInString(label) > 40 || strings.IndexFunc(label, unicode.IsControl) >= 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	shareRemarkMu.Lock()
	defer shareRemarkMu.Unlock()
	members, _ := shareRoster(r.Context(), true)
	if m := members[in.ID]; m == nil || m.Name != in.Name {
		http.Error(w, "member changed", http.StatusConflict)
		return
	}
	labels, err := readShareRemarks()
	if err != nil {
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}
	if label == "" || label == in.Name {
		delete(labels, in.ID)
	} else {
		labels[in.ID] = label
	}
	b, err := json.Marshal(labels)
	if err != nil || os.MkdirAll(filepath.Dir(shareRemarkPath()), 0700) != nil || steady.WriteFile(shareRemarkPath(), b, 0600) != nil {
		http.Error(w, "write failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]string{"remark": labels[in.ID]})
}
