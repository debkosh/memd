package ui

import (
	"net/http"
	"path"
	"strings"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/config"
	"github.com/debkosh/memd/server/internal/logs"
	"github.com/debkosh/memd/server/internal/storage"
)

// startView is how far the user is with the Get started page: a memory and a
// connector to it, an agent connected, and something saved.
type startView struct {
	DirectoryID   string `json:"directory_id,omitempty"`
	DirectoryName string `json:"directory_name,omitempty"`
	// Hosted is whether the files are kept on this server, not in a Git repo.
	Hosted    bool   `json:"hosted"`
	URL       string `json:"url,omitempty"`
	Connected bool   `json:"connected"`
	Saved     *saved `json:"saved,omitempty"`
}

// saved is something an agent wrote: the file, and its first line if it has one.
type saved struct {
	Path string `json:"path"`
	Text string `json:"text"`
}

// GET /api/start tells how far the user is; POST first makes whatever of their
// memory and its connector is missing.
func (h *Handler) startAPI(w http.ResponseWriter, r *http.Request) {
	user := userFromContext(r.Context())
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		if err := h.makeFirstMemory(user); err != nil {
			logs.ErrorUser(user.ID, "first memory: %v", err)
			httpErr(w, statusForAccountError(err), err)
			return
		}
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, h.startView(user.ID))
}

// makeFirstMemory gives a user who has none a directory, kept on this server,
// and a connector for their agents. Who keeps a new user's files is decided
// here and nowhere else.
func (h *Handler) makeFirstMemory(user *account.User) error {
	h.starting.Lock()
	defer h.starting.Unlock()
	if h.firstConnector(user.ID) != nil {
		return nil
	}
	var id string
	for _, d := range h.reg.DirectoriesForUser(user.ID) {
		if d.OwnerUserID == user.ID && d.TeamID == "" {
			id = d.ID
			break
		}
	}
	if id == "" {
		var err error
		id, err = h.reg.AddDirectoryForUserManaged(user.ID, config.Directory{
			Name: "personal", Description: "Personal memory", Backend: "local",
		}, false)
		if err != nil {
			return err
		}
	}
	_, err := h.reg.AddConnectorForUser(user.ID, config.Connector{
		Name: "My agents", Kind: config.ConnectorKindMCP, DirectoryIDs: []string{id}, Write: true,
	})
	return err
}

// firstConnector is the connector the page shows: one an agent has used if
// there is one, else the user's first.
func (h *Handler) firstConnector(userID string) *config.Connector {
	var first *config.Connector
	for _, c := range h.reg.ConnectorsForUser(userID) {
		if c.OwnerUserID != userID {
			continue
		}
		if c.Connected {
			return &c
		}
		if first == nil {
			first = &c
		}
	}
	return first
}

func (h *Handler) startView(userID string) startView {
	c := h.firstConnector(userID)
	if c == nil {
		return startView{}
	}
	v := startView{URL: h.connectorURL(*c), Connected: c.Connected}
	for _, d := range h.reg.DirectoriesForConnector(c) {
		s := firstSaved(d.Backend)
		if v.DirectoryID == "" || s != nil {
			v.DirectoryID, v.DirectoryName, v.Hosted = d.Directory.ID, d.Directory.Name, d.Directory.Backend == "local"
		}
		if s != nil {
			v.Saved = s
			break
		}
	}
	return v
}

// firstSaved finds something written to a memory beyond the MEMORY.md and
// index.md files memd makes itself, or nil.
func firstSaved(b storage.Backend) *saved {
	if b == nil {
		return nil
	}
	files, err := b.List()
	if err != nil {
		return nil
	}
	for _, p := range files {
		if base := path.Base(p); base != "index.md" && p != "MEMORY.md" {
			return &saved{Path: p, Text: savedLine(b, p)}
		}
	}
	raw, err := b.ReadRaw("MEMORY.md")
	if err != nil || storage.IsStarterIndex(raw) {
		return nil
	}
	return &saved{Path: "MEMORY.md"} // its first line is about the file itself
}

// savedLine is the first line of text in a Markdown file, without its list
// mark. Other files give none.
func savedLine(b storage.Backend, p string) string {
	if !strings.HasSuffix(strings.ToLower(p), ".md") {
		return ""
	}
	raw, err := b.ReadRaw(p)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(storage.ParsePage(raw).Body), "\n") {
		line = strings.TrimLeft(strings.TrimSpace(line), "-*> ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if r := []rune(line); len(r) > 160 {
			line = string(r[:160]) + "…"
		}
		return line
	}
	return ""
}
