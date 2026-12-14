package registry

import (
	"context"
	crand "crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/config"
	"github.com/debkosh/memd/server/internal/feature"
	"github.com/debkosh/memd/server/internal/logs"
	"github.com/debkosh/memd/server/internal/storage"
	"github.com/debkosh/memd/server/internal/token"
)

// builtinFeatures is the immutable set of features memd ships; used to validate
// feature toggles and to scaffold a feature folder's _feature.md on enable.
var builtinFeatures = feature.Builtins()

// Connector aliases the on-disk type so callers don't need both imports.
type Connector = config.Connector

// DirectoryView pairs a directory's config with its open backend.
//
// CanWrite reports whether the resolving connector may mutate this directory.
// It is true when the connector's owner owns the directory, or when the
// directory is team-shared read-write and the owner holds a write-capable team
// role (owner/admin/member). Viewers — and every non-owner when the directory
// is shared read-only — get read-only team access.
//
// SharedBy is the directory owner's label (display name or username) when the
// directory belongs to someone other than the resolving connector's owner;
// empty for the owner's own directories. The MCP layer uses it to tell agents
// whose memory a shared directory is.
type DirectoryView struct {
	Directory config.Directory
	Backend   storage.Backend
	CanWrite  bool
	SharedBy  string
}

// Registry holds directories + connectors and the open backends behind them.
type Registry struct {
	mu         sync.RWMutex
	cfg        *config.Config
	persistent bool
	accounts   *account.Store
	backends   map[string]storage.Backend // directory ID → backend

	// branchBackends holds per-connector git clones for team directories a
	// connector reaches without owning: each one works on its own branch
	// (memd/<username>-<connectorID>) with commits authored as the connector's
	// owner, so a shared directory gets reviewable, attributable history
	// instead of anonymous writes to the directory branch. Keyed by
	// branchBackendKey; populated lazily on first connector access.
	branchBackends map[string]storage.Backend
}

// NewPersistent loads config.json from disk and opens every directory's backend.
// Backends that fail to open are skipped (logged to stderr); the registry is
// still usable for the remaining directories.
func NewPersistent() (*Registry, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	r := &Registry{cfg: c, persistent: true, backends: map[string]storage.Backend{}}
	for _, d := range c.Directories {
		b, err := r.openBackend(d)
		if err != nil {
			logs.Error("directory %q failed to open: %v", d.Name, err)
			continue
		}
		r.backends[backendKey(d.OwnerUserID, d.ID)] = b
	}
	return r, nil
}

// NewAccountBacked loads user-owned directories/connectors from the SQL
// account store. Configured mode uses this; config.json is a legacy import
// source only.
func NewAccountBacked(ctx context.Context, accounts *account.Store) (*Registry, error) {
	r := &Registry{cfg: &config.Config{}, accounts: accounts, backends: map[string]storage.Backend{}}
	users, err := accounts.ListUsers(ctx)
	if err != nil {
		return nil, err
	}
	for _, user := range users {
		dirs, err := accounts.ListUserDirectories(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		for _, d := range dirs {
			r.cfg.Directories = append(r.cfg.Directories, d)
			b, err := r.openBackend(d)
			if err != nil {
				logs.Error("directory %q failed to open: %v", d.Name, err)
				continue
			}
			r.backends[backendKey(d.OwnerUserID, d.ID)] = b
		}
		connectors, err := accounts.ListUserConnectors(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		r.cfg.Connectors = append(r.cfg.Connectors, connectors...)
	}
	return r, nil
}

// NewEphemeral creates an in-memory registry that does not persist to disk.
// Used by quick mode.
func NewEphemeral() *Registry {
	return &Registry{
		cfg:      &config.Config{},
		backends: map[string]storage.Backend{},
	}
}

// resolveLocalPath applies the local-directory policy. A caller-supplied path
// is honoured only when allowCustom is true; otherwise (and whenever no path is
// given) memd creates and uses a sandboxed directory at
// <ManagedLocalRoot>/<ownerUserID>/<dirID>.
func resolveLocalPath(d *config.Directory, allowCustom bool) error {
	custom := strings.TrimSpace(d.LocalPath)
	if custom != "" {
		if !allowCustom {
			return errors.New("choosing a local directory path is only available for local accounts; create a name-only directory or use a git backend instead")
		}
		d.LocalPath = custom
		return nil
	}
	root, err := config.ManagedLocalRoot()
	if err != nil {
		return err
	}
	if !safePathSegment(d.OwnerUserID) || !safePathSegment(d.ID) {
		return fmt.Errorf("cannot derive a managed directory path")
	}
	dir := filepath.Join(root, d.OwnerUserID, d.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	d.LocalPath = dir
	return nil
}

// safePathSegment reports whether s is a single, traversal-free path segment.
// Owner and directory IDs are server-generated and always satisfy this; the
// check is a guard against any future ID format change.
func safePathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, `/\`) && !strings.Contains(s, "..")
}

func (r *Registry) openBackend(d config.Directory) (storage.Backend, error) {
	switch d.Backend {
	case "local":
		l, err := storage.NewLocal(d.LocalPath)
		if err != nil {
			return nil, err
		}
		if err := l.EnsureIndex(d.Description); err != nil {
			return nil, err
		}
		return storage.WrapIndexed(l), nil
	case "git":
		if d.Git == nil {
			return nil, errors.New("git directory missing config")
		}
		workdirs, err := config.WorkdirsRoot()
		if err != nil {
			return nil, err
		}
		g, err := storage.NewGit(storage.GitConfig{
			WorkDir:       filepath.Join(workdirs, d.ID),
			RemoteURL:     d.Git.RemoteURL,
			Branch:        d.Git.Branch,
			BasePath:      d.Git.BasePath,
			AuthorName:    d.Git.AuthorName,
			AuthorEmail:   d.Git.AuthorEmail,
			AuthUsername:  d.Git.AuthUsername,
			AuthToken:     d.Git.AuthToken,
			SSHKeyPath:    d.Git.SSHKeyPath,
			WaitForWrites: parseDurationOrZero(d.Git.WaitForWrites),
			SaveEvery:     parseDurationOrZero(d.Git.SaveEvery),
		})
		if err != nil {
			return nil, err
		}
		if err := g.EnsureIndex(d.Description); err != nil {
			return nil, err
		}
		return storage.WrapIndexed(g), nil
	}
	return nil, fmt.Errorf("unknown backend %q", d.Backend)
}

func (r *Registry) save() error {
	if !r.persistent {
		return nil
	}
	return config.Save(r.cfg)
}

// --- Reads ---

func (r *Registry) Directories() []config.Directory {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]config.Directory, len(r.cfg.Directories))
	copy(out, r.cfg.Directories)
	return out
}

func (r *Registry) Connectors() []config.Connector {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]config.Connector, len(r.cfg.Connectors))
	for i := range r.cfg.Connectors {
		out[i] = cloneConnector(r.cfg.Connectors[i])
	}
	return out
}

// cloneConnector returns a copy whose slices have their own backing arrays,
// so callers can't observe (or race with) later in-place registry mutations.
func cloneConnector(c config.Connector) config.Connector {
	c.DirectoryIDs = append([]string(nil), c.DirectoryIDs...)
	c.AttachTeams = append([]string(nil), c.AttachTeams...)
	return c
}

// ConnectorByToken returns the connector with this token, or nil.
func (r *Registry) ConnectorByToken(tok string) *Connector {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for i := range r.cfg.Connectors {
		if subtle.ConstantTimeCompare([]byte(r.cfg.Connectors[i].Token), []byte(tok)) == 1 {
			c := cloneConnector(r.cfg.Connectors[i])
			return &c
		}
	}
	return nil
}

// DirectoriesForConnector returns the directories this connector can access.
//
// A connector reaches a directory when its owner owns the directory, or when
// the directory is team-shared with a team the owner can view. This lets a team
// member point their own connector at a team directory owned by a teammate;
// each member keeps a distinct connector (and token), so the activity log
// attributes every operation to whoever acted. Write access is reported per
// directory via DirectoryView.CanWrite.
func (r *Registry) DirectoriesForConnector(c *Connector) []DirectoryView {
	viewTeams, writeTeams, _ := r.teamAccessForUser(c.OwnerUserID)
	r.mu.RLock()
	// Resolve the effective directory list: the explicitly attached IDs in
	// their stored order, then — for every team the connector follows and the
	// owner still belongs to — that team's READ-ONLY shared directories
	// (teammates' memories the owner cannot write), deduplicated. Team
	// resolution is dynamic: directories shared after the connector was
	// created appear automatically, and leaving a team drops its directories.
	// Writable directories never attach implicitly.
	attachTeams := map[string]bool{}
	for _, teamID := range c.AttachTeams {
		if viewTeams[teamID] {
			attachTeams[teamID] = true
		}
	}
	var candidates []config.Directory
	seen := map[string]bool{}
	for _, id := range c.DirectoryIDs {
		for _, d := range r.cfg.Directories {
			if d.ID != id {
				continue
			}
			owned := d.OwnerUserID == c.OwnerUserID
			if !owned && (d.TeamID == "" || !viewTeams[d.TeamID]) {
				continue
			}
			candidates = append(candidates, d)
			seen[d.ID] = true
			break
		}
	}
	for _, d := range r.cfg.Directories {
		if seen[d.ID] || d.TeamID == "" || !attachTeams[d.TeamID] {
			continue
		}
		if d.OwnerUserID == c.OwnerUserID || teamCanWriteDir(d, writeTeams) {
			continue // writable for this owner: attach explicitly, never via team
		}
		candidates = append(candidates, d)
		seen[d.ID] = true
	}

	var out []DirectoryView
	var pending []DirectoryView // git dirs needing a per-connector branch backend
	for _, d := range candidates {
		owned := d.OwnerUserID == c.OwnerUserID
		view := DirectoryView{Directory: d, CanWrite: owned || teamCanWriteDir(d, writeTeams)}
		// On a git directory the branch (main) is written directly only by
		// the designated main connector, or — when none is designated — by
		// the owner's own connectors. Every other connector works on its
		// own branch, so its commits are attributable and the directory
		// branch changes only by merging. This is uniform for personal and
		// team directories: the rule is about ownership and designation, not
		// team scope. (Local directories have no branches; all connectors
		// share the folder.)
		designated := owned && d.OwnerConnectorID != "" && d.OwnerConnectorID == c.ID
		ownerDefault := owned && d.OwnerConnectorID == ""
		writesMainBranch := designated || ownerDefault
		if d.Backend == "git" && !writesMainBranch {
			if b := r.branchBackends[branchBackendKey(d, c)]; b != nil {
				view.Backend = b
				out = append(out, view)
			} else {
				pending = append(pending, view)
			}
			continue
		}
		if b := r.backends[backendKey(d.OwnerUserID, d.ID)]; b != nil {
			view.Backend = b
			out = append(out, view)
		}
	}
	r.mu.RUnlock()

	// Open missing branch clones outside the lock: the first access clones the
	// remote, which is slow and must not block unrelated registry calls.
	for _, view := range pending {
		b := r.openBranchBackendCached(view.Directory, c)
		if b == nil {
			continue
		}
		view.Backend = b
		out = append(out, view)
	}
	// Label foreign-owned directories with their owner, so agents can be told
	// whose memory they are reading. Outside the lock: it reads the account DB.
	labels := map[string]string{}
	for i := range out {
		ownerID := out[i].Directory.OwnerUserID
		if ownerID == c.OwnerUserID {
			continue
		}
		label, ok := labels[ownerID]
		if !ok {
			label = r.ownerLabel(ownerID)
			labels[ownerID] = label
		}
		out[i].SharedBy = label
	}
	return out
}

// ownerLabel resolves a user ID to a human label (display name, else
// username) for attribution in agent-facing output. Best-effort: an unknown
// user or a registry without accounts yields "".
func (r *Registry) ownerLabel(userID string) string {
	if r.accounts == nil || userID == "" {
		return ""
	}
	user, err := r.accounts.UserByID(context.Background(), userID)
	if err != nil {
		return ""
	}
	if user.DisplayName != "" {
		return user.DisplayName
	}
	return user.Username
}

// teamCanWriteDir reports whether a write-capable team role may mutate d: the
// directory must be team-shared, the role write-capable, and the share not
// read-only. Ownership is checked separately by callers.
func teamCanWriteDir(d config.Directory, writeTeams map[string]bool) bool {
	return d.TeamID != "" && writeTeams[d.TeamID] && d.ShareMode != config.ShareModeReadOnly
}

// normalizeAttachTeams validates and dedupes a connector's follow-the-team
// list: the owner must belong to every listed team (viewTeams), and a
// team-scoped connector may only follow its own team.
func normalizeAttachTeams(attachTeams []string, connectorTeamID string, viewTeams map[string]bool) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, teamID := range attachTeams {
		if teamID == "" || seen[teamID] {
			continue
		}
		if !viewTeams[teamID] {
			return nil, fmt.Errorf("you are not a member of team %s", teamID)
		}
		if connectorTeamID != "" && teamID != connectorTeamID {
			return nil, errors.New("a team connector may only attach its own team's directories")
		}
		seen[teamID] = true
		out = append(out, teamID)
	}
	return out, nil
}

// openBranchBackendCached returns the per-connector branch backend for a team
// git directory, opening (cloning) it on first use. Returns nil when the
// backend cannot be opened; the next access retries.
func (r *Registry) openBranchBackendCached(d config.Directory, c *Connector) storage.Backend {
	key := branchBackendKey(d, c)
	b, err := r.openBranchBackend(d, c)
	if err != nil {
		logs.Error("branch clone for directory %q connector %q failed: %v", d.Name, c.Name, err)
		return nil
	}
	r.mu.Lock()
	if existing := r.branchBackends[key]; existing != nil {
		// Another request opened it concurrently; keep the first one.
		r.mu.Unlock()
		_ = b.Close()
		return existing
	}
	if r.branchBackends == nil {
		r.branchBackends = map[string]storage.Backend{}
	}
	r.branchBackends[key] = b
	r.mu.Unlock()
	return b
}

// openBranchBackend builds a dedicated git clone for one (directory, connector)
// pair: its own workdir, a memd/<username>-<connectorID> branch forked from the
// directory's branch, commits authored as the connector's owner, and read-stat
// bumping disabled so read-only sessions never dirty the branch.
func (r *Registry) openBranchBackend(d config.Directory, c *Connector) (storage.Backend, error) {
	if d.Git == nil {
		return nil, errors.New("git directory missing config")
	}
	if !safePathSegment(d.ID) || !safePathSegment(c.OwnerUserID) || !safePathSegment(c.ID) {
		return nil, errors.New("cannot derive a branch workdir path")
	}
	authorName, authorEmail, branchUser := r.connectorAuthor(c)
	workdirs, err := config.WorkdirsRoot()
	if err != nil {
		return nil, err
	}
	g, err := storage.NewGit(storage.GitConfig{
		// Separate clone per (directory, connector-owner, connector).
		WorkDir:          filepath.Join(workdirs, d.ID+"--"+c.OwnerUserID+"--"+c.ID),
		RemoteURL:        d.Git.RemoteURL,
		Branch:           "memd/" + branchUser + "-" + c.ID,
		BaseBranch:       d.Git.Branch,
		BasePath:         d.Git.BasePath,
		AuthorName:       authorName,
		AuthorEmail:      authorEmail,
		AuthUsername:     d.Git.AuthUsername,
		AuthToken:        d.Git.AuthToken,
		SSHKeyPath:       d.Git.SSHKeyPath,
		WaitForWrites:    parseDurationOrZero(d.Git.WaitForWrites),
		SaveEvery:        parseDurationOrZero(d.Git.SaveEvery),
		DisableReadStats: true,
	})
	if err != nil {
		return nil, err
	}
	return storage.WrapIndexed(g), nil
}

// connectorAuthor resolves the commit identity for a connector's branch clone:
// the owner's display name (or username) as author, their account email when
// present, and a branch-name-safe slug of the username.
func (r *Registry) connectorAuthor(c *Connector) (name, email, branchUser string) {
	name = "memd"
	branchUser = "user"
	if r.accounts != nil {
		if user, err := r.accounts.UserByID(context.Background(), c.OwnerUserID); err == nil {
			if user.DisplayName != "" {
				name = user.DisplayName
			} else if user.Username != "" {
				name = user.Username
			}
			email = user.Email
			if slug := branchSlug(user.Username); slug != "" {
				branchUser = slug
			}
		}
	}
	if email == "" {
		email = branchUser + "@memd.local"
	}
	return name, email, branchUser
}

// branchSlug reduces a username to characters that are always valid in a git
// branch name segment.
func branchSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

func branchBackendKey(d config.Directory, c *Connector) string {
	return d.OwnerUserID + "\x00" + d.ID + "\x00" + c.OwnerUserID + "\x00" + c.ID
}

// DirectoryForConnector returns one specific directory if the connector has access.
func (r *Registry) DirectoryForConnector(c *Connector, id string) *DirectoryView {
	for _, dv := range r.DirectoriesForConnector(c) {
		if dv.Directory.ID == id {
			d := dv
			return &d
		}
	}
	return nil
}

// --- Mutations ---

func (r *Registry) AddDirectory(d config.Directory) (string, error) {
	// Trusted/internal caller (e.g. quick mode): a custom local path is allowed.
	return r.addDirectory(d.OwnerUserID, d, true)
}

// AddDirectoryForUser adds a directory on behalf of a trusted caller, allowing
// a custom local path. Hosted UI flows should use AddDirectoryForUserManaged.
func (r *Registry) AddDirectoryForUser(ownerUserID string, d config.Directory) (string, error) {
	return r.addDirectory(ownerUserID, d, true)
}

// AddDirectoryForUserManaged adds a directory subject to the hosted policy.
// When allowCustomLocalPath is false, a caller-supplied local path is rejected
// and a name-only local directory is sandboxed under a per-user managed root.
func (r *Registry) AddDirectoryForUserManaged(ownerUserID string, d config.Directory, allowCustomLocalPath bool) (string, error) {
	return r.addDirectory(ownerUserID, d, allowCustomLocalPath)
}

func (r *Registry) addDirectory(ownerUserID string, d config.Directory, allowCustomLocalPath bool) (string, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), ownerUserID); err != nil {
			return "", err
		}
		if d.TeamID != "" {
			ok, err := r.accounts.CanManageTeamData(context.Background(), d.TeamID, ownerUserID)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", account.ErrForbidden
			}
		}
	}
	d.OwnerUserID = ownerUserID
	d.ShareMode = config.NormalizeShareMode(d.ShareMode)
	if d.TeamID == "" {
		d.ShareMode = ""
	}
	if d.ID == "" {
		d.ID = newID()
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	if d.Backend == "local" {
		if err := resolveLocalPath(&d, allowCustomLocalPath); err != nil {
			return "", err
		}
	}
	b, err := r.openBackend(d)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.cfg.Directories = append(r.cfg.Directories, d)
	r.backends[backendKey(d.OwnerUserID, d.ID)] = b
	r.mu.Unlock()
	if r.accounts != nil {
		if err := r.accounts.UpsertUserDirectory(context.Background(), ownerUserID, d); err != nil {
			return "", err
		}
	} else if err := r.save(); err != nil {
		return "", err
	}
	return d.ID, nil
}

// UpdateDirectoryTeamForActor rescopes a directory to a team (or back to
// personal when teamID is empty) and sets its share mode. shareMode is
// normalised via config.NormalizeShareMode; it is forced back to read-write
// when the directory ends up personal, where it has no meaning.
func (r *Registry) UpdateDirectoryTeamForActor(actorUserID, id, teamID, shareMode string) (config.Directory, error) {
	shareMode = config.NormalizeShareMode(shareMode)
	if teamID == "" {
		shareMode = ""
	}
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return config.Directory{}, err
		}
		if teamID != "" {
			ok, err := r.accounts.CanManageTeamData(context.Background(), teamID, actorUserID)
			if err != nil {
				return config.Directory{}, err
			}
			if !ok {
				return config.Directory{}, account.ErrForbidden
			}
		}
	}
	_, _, manageTeams := r.teamAccessForUser(actorUserID)
	r.mu.Lock()
	idx := -1
	for i, d := range r.cfg.Directories {
		if d.ID != id {
			continue
		}
		if d.OwnerUserID == actorUserID || (d.TeamID != "" && manageTeams[d.TeamID]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Directory{}, errors.New("directory not found")
	}
	current := r.cfg.Directories[idx]
	if current.OwnerUserID != actorUserID && (current.TeamID == "" || !manageTeams[current.TeamID]) {
		r.mu.Unlock()
		return config.Directory{}, account.ErrForbidden
	}
	if current.TeamID != "" && current.TeamID != teamID && !manageTeams[current.TeamID] {
		r.mu.Unlock()
		return config.Directory{}, account.ErrForbidden
	}
	if current.TeamID != teamID {
		// Team scope changed: cached per-connector branch clones were built
		// for the old scope (or are now unnecessary). Drop them all; valid
		// connectors re-open lazily.
		r.closeBranchBackendsLocked(func(parts []string) bool {
			return parts[0] == current.OwnerUserID && parts[1] == current.ID
		})
	}
	current.TeamID = teamID
	current.ShareMode = shareMode
	r.cfg.Directories[idx] = current
	r.mu.Unlock()
	if r.accounts != nil {
		if err := r.accounts.UpsertUserDirectory(context.Background(), current.OwnerUserID, current); err != nil {
			return config.Directory{}, err
		}
	} else if err := r.save(); err != nil {
		return config.Directory{}, err
	}
	return current, nil
}

// UpdateDirectoryDetailsForActor renames a directory and/or updates its
// description. Nil fields are left unchanged. The directory's owner or a
// manager of its team may edit.
func (r *Registry) UpdateDirectoryDetailsForActor(actorUserID, id string, name, description *string) (config.Directory, error) {
	if name != nil && strings.TrimSpace(*name) == "" {
		return config.Directory{}, errors.New("name is required")
	}
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return config.Directory{}, err
		}
	}
	_, _, manageTeams := r.teamAccessForUser(actorUserID)
	r.mu.Lock()
	idx := -1
	for i, d := range r.cfg.Directories {
		if d.ID != id {
			continue
		}
		if d.OwnerUserID == actorUserID || (d.TeamID != "" && manageTeams[d.TeamID]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Directory{}, errors.New("directory not found")
	}
	current := r.cfg.Directories[idx]
	if name != nil {
		current.Name = strings.TrimSpace(*name)
	}
	if description != nil {
		current.Description = *description
	}
	r.cfg.Directories[idx] = current
	r.mu.Unlock()
	if r.accounts != nil {
		if err := r.accounts.UpsertUserDirectory(context.Background(), current.OwnerUserID, current); err != nil {
			return config.Directory{}, err
		}
	} else if err := r.save(); err != nil {
		return config.Directory{}, err
	}
	return current, nil
}

// UpdateDirectoryOwnerConnectorForActor designates (or clears, with "") the one
// connector allowed to work directly on a team git directory's branch. Only the
// directory's owner may designate, and the connector must be theirs too —
// the directory branch never opens up to another user's token.
func (r *Registry) UpdateDirectoryOwnerConnectorForActor(actorUserID, id, connectorID string) (config.Directory, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return config.Directory{}, err
		}
	}
	r.mu.Lock()
	idx := -1
	for i, d := range r.cfg.Directories {
		if d.ID == id && d.OwnerUserID == actorUserID {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Directory{}, errors.New("directory not found")
	}
	if connectorID != "" {
		found := false
		for _, c := range r.cfg.Connectors {
			if c.ID == connectorID && c.OwnerUserID == actorUserID {
				found = true
				break
			}
		}
		if !found {
			r.mu.Unlock()
			return config.Directory{}, errors.New("connector not found or not yours")
		}
	}
	current := r.cfg.Directories[idx]
	current.OwnerConnectorID = connectorID
	r.cfg.Directories[idx] = current
	// Designation changed: which connectors branch shifts, so drop every
	// cached branch clone for this directory; they re-open under the new rule.
	r.closeBranchBackendsForDirLocked(actorUserID, id)
	r.mu.Unlock()
	if r.accounts != nil {
		if err := r.accounts.UpsertUserDirectory(context.Background(), current.OwnerUserID, current); err != nil {
			return config.Directory{}, err
		}
	} else if err := r.save(); err != nil {
		return config.Directory{}, err
	}
	return current, nil
}

// SetDirectoryFeatureForActor enables or disables a built-in feature on a
// directory. Enablement is independent of folder presence — disabling keeps the
// folder and its data, it just stops surfacing the feature. On enable, the
// feature folder's `_feature.md` (the user-preference layer) is scaffolded if
// missing. The directory's owner or a manager of its team may toggle.
func (r *Registry) SetDirectoryFeatureForActor(actorUserID, id, featureKey string, enabled bool) (config.Directory, error) {
	feat, ok := builtinFeatures.Lookup(featureKey)
	if !ok {
		return config.Directory{}, fmt.Errorf("unknown feature: %s", featureKey)
	}
	if enabled && feat.ComingSoon {
		return config.Directory{}, fmt.Errorf("feature %s is not available yet", featureKey)
	}
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return config.Directory{}, err
		}
	}
	_, _, manageTeams := r.teamAccessForUser(actorUserID)
	r.mu.Lock()
	idx := -1
	for i, d := range r.cfg.Directories {
		if d.ID != id {
			continue
		}
		if d.OwnerUserID == actorUserID || (d.TeamID != "" && manageTeams[d.TeamID]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Directory{}, errors.New("directory not found")
	}
	current := r.cfg.Directories[idx]
	current.Features = setDirectoryFeature(current.Features, featureKey, enabled)
	r.cfg.Directories[idx] = current
	backend := r.backends[backendKey(current.OwnerUserID, current.ID)]
	r.mu.Unlock()

	// Scaffold the feature folder and its _feature.md preference overlay outside
	// the lock — a write may block on a git backend. The backend's Write does
	// MkdirAll, so this also creates the folder when it is absent. Best-effort: a
	// failure here does not undo the toggle.
	if enabled && backend != nil {
		path := feat.Folder + "/_feature.md"
		if _, err := backend.Read(path); err != nil {
			if werr := backend.Write(path, []byte(feat.PreferencesTemplate()), "memd: scaffold "+featureKey+" feature"); werr != nil {
				logs.Error("scaffold %s for directory %q: %v", path, current.Name, werr)
			}
		}
		// For git directories, push the new feature folder to the directory
		// branch now, then flush every cached per-connector branch backend so
		// each connector branch merges main and sees the feature folder
		// immediately instead of waiting for its own debounce/safety cycle.
		if current.Backend == "git" {
			if err := backend.Flush(); err != nil {
				logs.Error("flush directory %q after enabling %s: %v", current.Name, featureKey, err)
			}
			r.flushBranchBackendsForDir(current.OwnerUserID, current.ID)
		}
	}

	if r.accounts != nil {
		if err := r.accounts.UpsertUserDirectory(context.Background(), current.OwnerUserID, current); err != nil {
			return config.Directory{}, err
		}
	} else if err := r.save(); err != nil {
		return config.Directory{}, err
	}
	return current, nil
}

// setDirectoryFeature returns features with featureKey set to enabled, updating
// an existing entry in place or appending a new one.
func setDirectoryFeature(features []config.DirectoryFeature, featureKey string, enabled bool) []config.DirectoryFeature {
	out := append([]config.DirectoryFeature(nil), features...)
	for i := range out {
		if out[i].Key == featureKey {
			out[i].Enabled = enabled
			return out
		}
	}
	return append(out, config.DirectoryFeature{Key: featureKey, Enabled: enabled})
}

func (r *Registry) DeleteDirectoryForActor(actorUserID, id string) error {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return err
		}
	}
	_, _, manageTeams := r.teamAccessForUser(actorUserID)
	r.mu.Lock()
	idx := -1
	var ownerUserID string
	for i, d := range r.cfg.Directories {
		if d.ID != id {
			continue
		}
		if d.OwnerUserID == actorUserID || (d.TeamID != "" && manageTeams[d.TeamID]) {
			idx = i
			ownerUserID = d.OwnerUserID
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return errors.New("directory not found")
	}
	if b := r.backends[backendKey(ownerUserID, id)]; b != nil {
		_ = b.Close()
	}
	delete(r.backends, backendKey(ownerUserID, id))
	r.closeBranchBackendsLocked(func(parts []string) bool {
		return parts[0] == ownerUserID && parts[1] == id
	})
	r.cfg.Directories = append(r.cfg.Directories[:idx], r.cfg.Directories[idx+1:]...)
	for i := range r.cfg.Connectors {
		if r.cfg.Connectors[i].OwnerUserID == ownerUserID {
			r.cfg.Connectors[i].DirectoryIDs = removeString(r.cfg.Connectors[i].DirectoryIDs, id)
		}
	}
	r.mu.Unlock()
	if r.accounts != nil {
		return r.accounts.DeleteUserDirectory(context.Background(), ownerUserID, id)
	}
	return r.save()
}

func (r *Registry) AddConnector(c config.Connector) (config.Connector, error) {
	return r.AddConnectorForUser(c.OwnerUserID, c)
}

func (r *Registry) AddConnectorForUser(ownerUserID string, c config.Connector) (config.Connector, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), ownerUserID); err != nil {
			return config.Connector{}, err
		}
		if c.TeamID != "" {
			ok, err := r.accounts.CanManageTeamData(context.Background(), c.TeamID, ownerUserID)
			if err != nil {
				return config.Connector{}, err
			}
			if !ok {
				return config.Connector{}, account.ErrForbidden
			}
		}
	}
	c.OwnerUserID = ownerUserID
	c.Kind = config.NormalizeConnectorKind(c.Kind)
	if c.Kind != config.ConnectorKindMCP && c.Kind != config.ConnectorKindHTTP {
		return config.Connector{}, fmt.Errorf("unknown connector kind: %s", c.Kind)
	}
	if c.ID == "" {
		c.ID = newID()
	}
	if c.Token == "" {
		tok, err := token.New()
		if err != nil {
			return config.Connector{}, err
		}
		c.Token = tok
	}
	if c.CreatedAt.IsZero() {
		c.CreatedAt = time.Now()
	}
	viewTeams, writeTeams, _ := r.teamAccessForUser(ownerUserID)
	attachTeams, err := normalizeAttachTeams(c.AttachTeams, c.TeamID, viewTeams)
	if err != nil {
		return config.Connector{}, err
	}
	c.AttachTeams = attachTeams
	r.mu.Lock()
	if r.accounts != nil || len(r.cfg.Directories) > 0 {
		if err := r.validateConnectorDirectoriesLocked(ownerUserID, c.TeamID, c.DirectoryIDs, c.Write, viewTeams, writeTeams); err != nil {
			r.mu.Unlock()
			return config.Connector{}, err
		}
	}
	if r.accounts != nil {
		// Persist before exposing the connector in memory, so a failed write
		// cannot leave a phantom connector that exists only until restart.
		r.mu.Unlock()
		if err := r.accounts.UpsertUserConnector(context.Background(), ownerUserID, c); err != nil {
			return config.Connector{}, err
		}
		r.mu.Lock()
		r.cfg.Connectors = append(r.cfg.Connectors, c)
		r.mu.Unlock()
		return c, nil
	}
	r.cfg.Connectors = append(r.cfg.Connectors, c)
	r.mu.Unlock()
	if err := r.save(); err != nil {
		r.dropConnectorFromMemory(ownerUserID, c.ID)
		return config.Connector{}, err
	}
	return c, nil
}

// dropConnectorFromMemory removes an optimistically added connector after its
// persist failed, keeping memory consistent with storage.
func (r *Registry) dropConnectorFromMemory(ownerUserID, id string) {
	r.mu.Lock()
	for i, c := range r.cfg.Connectors {
		if c.ID == id && c.OwnerUserID == ownerUserID {
			r.cfg.Connectors = append(r.cfg.Connectors[:i], r.cfg.Connectors[i+1:]...)
			break
		}
	}
	r.mu.Unlock()
}

// storeConnectorInMemory writes back a connector that was just persisted,
// matching by id and owner.
func (r *Registry) storeConnectorInMemory(updated config.Connector) {
	r.mu.Lock()
	for i, c := range r.cfg.Connectors {
		if c.ID == updated.ID && c.OwnerUserID == updated.OwnerUserID {
			r.cfg.Connectors[i] = updated
			break
		}
	}
	r.mu.Unlock()
}

// UpdateConnector edits a connector's name, kind, directory access, and
// write flag. The token, ID, and creation time are preserved.
// Returns the updated connector.
func (r *Registry) UpdateConnector(id, name, kind string, directoryIDs []string, write bool) (config.Connector, error) {
	return r.UpdateConnectorForUser("", id, name, kind, directoryIDs, nil, write)
}

func (r *Registry) UpdateConnectorForUser(ownerUserID, id, name, kind string, directoryIDs, attachTeams []string, write bool) (config.Connector, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), ownerUserID); err != nil {
			return config.Connector{}, err
		}
	}
	if name == "" {
		return config.Connector{}, errors.New("name is required")
	}
	if len(directoryIDs) == 0 && len(attachTeams) == 0 {
		return config.Connector{}, errors.New("at least one directory or team is required")
	}
	kind = config.NormalizeConnectorKind(kind)
	if kind != config.ConnectorKindMCP && kind != config.ConnectorKindHTTP {
		return config.Connector{}, fmt.Errorf("unknown connector kind: %s", kind)
	}
	viewTeams, writeTeams, _ := r.teamAccessForUser(ownerUserID)
	r.mu.Lock()
	idx := -1
	for i, c := range r.cfg.Connectors {
		if c.ID == id && c.OwnerUserID == ownerUserID {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Connector{}, errors.New("connector not found")
	}
	if err := r.validateConnectorDirectoriesLocked(ownerUserID, r.cfg.Connectors[idx].TeamID, directoryIDs, write, viewTeams, writeTeams); err != nil {
		r.mu.Unlock()
		return config.Connector{}, err
	}
	normalizedAttach, err := normalizeAttachTeams(attachTeams, r.cfg.Connectors[idx].TeamID, viewTeams)
	if err != nil {
		r.mu.Unlock()
		return config.Connector{}, err
	}
	updated := r.cfg.Connectors[idx]
	updated.Name = name
	updated.Kind = kind
	updated.DirectoryIDs = append([]string(nil), directoryIDs...)
	updated.AttachTeams = normalizedAttach
	updated.Write = write
	if r.accounts != nil {
		// Persist first; memory only reflects writes that actually landed.
		r.mu.Unlock()
		if err := r.accounts.UpsertUserConnector(context.Background(), ownerUserID, updated); err != nil {
			return config.Connector{}, err
		}
		r.storeConnectorInMemory(updated)
		return updated, nil
	}
	prev := r.cfg.Connectors[idx]
	r.cfg.Connectors[idx] = updated
	r.mu.Unlock()
	if err := r.save(); err != nil {
		r.storeConnectorInMemory(prev)
		return config.Connector{}, err
	}
	return updated, nil
}

func (r *Registry) UpdateConnectorForActor(actorUserID, id, name, kind string, directoryIDs, attachTeams []string, write bool, teamID string) (config.Connector, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return config.Connector{}, err
		}
		if teamID != "" {
			ok, err := r.accounts.CanManageTeamData(context.Background(), teamID, actorUserID)
			if err != nil {
				return config.Connector{}, err
			}
			if !ok {
				return config.Connector{}, account.ErrForbidden
			}
		}
	}
	if name == "" {
		return config.Connector{}, errors.New("name is required")
	}
	if len(directoryIDs) == 0 && len(attachTeams) == 0 {
		return config.Connector{}, errors.New("at least one directory or team is required")
	}
	kind = config.NormalizeConnectorKind(kind)
	if kind != config.ConnectorKindMCP && kind != config.ConnectorKindHTTP {
		return config.Connector{}, fmt.Errorf("unknown connector kind: %s", kind)
	}
	viewTeams, writeTeams, manageTeams := r.teamAccessForUser(actorUserID)
	// Attach-teams follow the connector OWNER's memberships (an admin actor
	// editing a team connector must not smuggle in their own teams). Resolve
	// the owner's team set before taking the lock: team lookups do DB I/O.
	ownerViewTeams := viewTeams
	r.mu.RLock()
	connOwnerID := ""
	for _, c := range r.cfg.Connectors {
		if c.ID == id {
			connOwnerID = c.OwnerUserID
			break
		}
	}
	r.mu.RUnlock()
	if connOwnerID != "" && connOwnerID != actorUserID {
		ownerViewTeams, _, _ = r.teamAccessForUser(connOwnerID)
	}
	r.mu.Lock()
	idx := -1
	for i, c := range r.cfg.Connectors {
		if c.ID != id {
			continue
		}
		if c.OwnerUserID == actorUserID || (c.TeamID != "" && manageTeams[c.TeamID]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Connector{}, errors.New("connector not found")
	}
	current := r.cfg.Connectors[idx]
	if current.OwnerUserID != actorUserID && (current.TeamID == "" || !manageTeams[current.TeamID]) {
		r.mu.Unlock()
		return config.Connector{}, account.ErrForbidden
	}
	if current.TeamID != "" && current.TeamID != teamID && !manageTeams[current.TeamID] {
		r.mu.Unlock()
		return config.Connector{}, account.ErrForbidden
	}
	if err := r.validateConnectorDirectoriesLocked(current.OwnerUserID, teamID, directoryIDs, write, viewTeams, writeTeams); err != nil {
		r.mu.Unlock()
		return config.Connector{}, err
	}
	normalizedAttach, err := normalizeAttachTeams(attachTeams, teamID, ownerViewTeams)
	if err != nil {
		r.mu.Unlock()
		return config.Connector{}, err
	}
	prev := current
	current.Name = name
	current.Kind = kind
	current.TeamID = teamID
	current.DirectoryIDs = append([]string(nil), directoryIDs...)
	current.AttachTeams = normalizedAttach
	current.Write = write
	if r.accounts != nil {
		// Persist first; memory only reflects writes that actually landed.
		r.mu.Unlock()
		if err := r.accounts.UpsertUserConnector(context.Background(), current.OwnerUserID, current); err != nil {
			return config.Connector{}, err
		}
		r.storeConnectorInMemory(current)
		return current, nil
	}
	r.cfg.Connectors[idx] = current
	r.mu.Unlock()
	if err := r.save(); err != nil {
		r.storeConnectorInMemory(prev)
		return config.Connector{}, err
	}
	return current, nil
}

// RotateConnector replaces the connector's token with a fresh one. The
// previous token stops authenticating immediately (any agent using it
// will need the new URL). Returns the updated connector.
func (r *Registry) RotateConnector(id string) (config.Connector, error) {
	return r.RotateConnectorForUser("", id)
}

func (r *Registry) RotateConnectorForUser(ownerUserID, id string) (config.Connector, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), ownerUserID); err != nil {
			return config.Connector{}, err
		}
	}
	tok, err := token.New()
	if err != nil {
		return config.Connector{}, err
	}
	r.mu.Lock()
	idx := -1
	for i, c := range r.cfg.Connectors {
		if c.ID == id && c.OwnerUserID == ownerUserID {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Connector{}, errors.New("connector not found")
	}
	prev := r.cfg.Connectors[idx]
	updated := prev
	updated.Token = tok
	if r.accounts != nil {
		// Persist first: the old token must keep working unless the new one
		// actually landed in storage.
		r.mu.Unlock()
		if err := r.accounts.UpsertUserConnector(context.Background(), ownerUserID, updated); err != nil {
			return config.Connector{}, err
		}
		r.storeConnectorInMemory(updated)
		return updated, nil
	}
	r.cfg.Connectors[idx] = updated
	r.mu.Unlock()
	if err := r.save(); err != nil {
		r.storeConnectorInMemory(prev)
		return config.Connector{}, err
	}
	return updated, nil
}

func (r *Registry) RotateConnectorForActor(actorUserID, id string) (config.Connector, error) {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return config.Connector{}, err
		}
	}
	tok, err := token.New()
	if err != nil {
		return config.Connector{}, err
	}
	_, _, manageTeams := r.teamAccessForUser(actorUserID)
	r.mu.Lock()
	idx := -1
	for i, c := range r.cfg.Connectors {
		if c.ID != id {
			continue
		}
		if c.OwnerUserID == actorUserID || (c.TeamID != "" && manageTeams[c.TeamID]) {
			idx = i
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return config.Connector{}, errors.New("connector not found")
	}
	prev := r.cfg.Connectors[idx]
	updated := prev
	updated.Token = tok
	if r.accounts != nil {
		// Persist first: the old token must keep working unless the new one
		// actually landed in storage.
		r.mu.Unlock()
		if err := r.accounts.UpsertUserConnector(context.Background(), updated.OwnerUserID, updated); err != nil {
			return config.Connector{}, err
		}
		r.storeConnectorInMemory(updated)
		return updated, nil
	}
	r.cfg.Connectors[idx] = updated
	r.mu.Unlock()
	if err := r.save(); err != nil {
		r.storeConnectorInMemory(prev)
		return config.Connector{}, err
	}
	return updated, nil
}

// removeConnectorFromMemory removes the connector, closes its branch backends,
// and clears any owner-connector designation pointing at it. It returns the
// directories whose designation was cleared so callers can persist them.
func (r *Registry) removeConnectorFromMemory(ownerUserID, id string) []config.Directory {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.cfg.Connectors {
		if c.ID == id && c.OwnerUserID == ownerUserID {
			r.cfg.Connectors = append(r.cfg.Connectors[:i], r.cfg.Connectors[i+1:]...)
			break
		}
	}
	r.closeBranchBackendsLocked(func(parts []string) bool {
		return parts[2] == ownerUserID && parts[3] == id
	})
	// Clear any owner-connector designation pointing at the deleted connector.
	// Clearing it changes which connectors branch, so drop the directory's
	// cached branch clones too; they re-open under the new rule.
	var cleared []config.Directory
	for i, d := range r.cfg.Directories {
		if d.OwnerUserID == ownerUserID && d.OwnerConnectorID == id {
			r.cfg.Directories[i].OwnerConnectorID = ""
			cleared = append(cleared, r.cfg.Directories[i])
			r.closeBranchBackendsForDirLocked(d.OwnerUserID, d.ID)
		}
	}
	return cleared
}

func (r *Registry) DeleteConnectorForActor(actorUserID, id string) error {
	if r.accounts != nil {
		if err := r.accounts.EnsureUserDataOwner(context.Background(), actorUserID); err != nil {
			return err
		}
	}
	_, _, manageTeams := r.teamAccessForUser(actorUserID)
	r.mu.Lock()
	idx := -1
	var ownerUserID string
	for i, c := range r.cfg.Connectors {
		if c.ID != id {
			continue
		}
		if c.OwnerUserID == actorUserID || (c.TeamID != "" && manageTeams[c.TeamID]) {
			idx = i
			ownerUserID = c.OwnerUserID
			break
		}
	}
	if idx < 0 {
		r.mu.Unlock()
		return errors.New("connector not found")
	}
	r.mu.Unlock()
	// Delete from storage first; a connector missing there (e.g. one that never
	// persisted) still gets removed from memory below.
	if r.accounts != nil {
		if err := r.accounts.DeleteUserConnector(context.Background(), ownerUserID, id); err != nil && !errors.Is(err, account.ErrNotFound) {
			return err
		}
	}
	cleared := r.removeConnectorFromMemory(ownerUserID, id)
	if r.accounts != nil {
		for _, d := range cleared {
			if err := r.accounts.UpsertUserDirectory(context.Background(), d.OwnerUserID, d); err != nil {
				return err
			}
		}
		return nil
	}
	return r.save()
}

func (r *Registry) ImportUserData(ownerUserID string, bundle account.UserDataBundle, replace bool) error {
	if r.accounts == nil {
		return errors.New("registry is not account-backed")
	}
	if err := r.accounts.ImportUserData(context.Background(), ownerUserID, bundle, replace); err != nil {
		return err
	}
	newBackends := make(map[string]storage.Backend, len(bundle.Directories))
	for _, d := range bundle.Directories {
		d.OwnerUserID = ownerUserID
		d.TeamID = ""
		b, err := r.openBackend(d)
		if err != nil {
			logs.Error("imported directory %q failed to open: %v", d.Name, err)
			continue
		}
		newBackends[backendKey(ownerUserID, d.ID)] = b
	}
	connectors := make([]config.Connector, len(bundle.Connectors))
	for i, c := range bundle.Connectors {
		c.OwnerUserID = ownerUserID
		c.TeamID = ""
		connectors[i] = c
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if replace {
		r.replaceUserDataLocked(ownerUserID, bundle.Directories, connectors, newBackends)
		return nil
	}

	for _, d := range bundle.Directories {
		d.OwnerUserID = ownerUserID
		d.TeamID = ""
		key := backendKey(ownerUserID, d.ID)
		found := false
		for i, existing := range r.cfg.Directories {
			if existing.OwnerUserID == ownerUserID && existing.ID == d.ID {
				if old := r.backends[key]; old != nil {
					_ = old.Close()
				}
				r.cfg.Directories[i] = d
				if b := newBackends[key]; b != nil {
					r.backends[key] = b
				} else {
					delete(r.backends, key)
				}
				found = true
				break
			}
		}
		if !found {
			r.cfg.Directories = append(r.cfg.Directories, d)
			if b := newBackends[key]; b != nil {
				r.backends[key] = b
			}
		}
	}
	for _, c := range connectors {
		found := false
		for i, existing := range r.cfg.Connectors {
			if existing.OwnerUserID == ownerUserID && existing.ID == c.ID {
				r.cfg.Connectors[i] = c
				found = true
				break
			}
		}
		if !found {
			r.cfg.Connectors = append(r.cfg.Connectors, c)
		}
	}
	return nil
}

func (r *Registry) replaceUserDataLocked(ownerUserID string, dirs []config.Directory, connectors []config.Connector, newBackends map[string]storage.Backend) {
	filteredDirs := r.cfg.Directories[:0]
	for _, d := range r.cfg.Directories {
		if d.OwnerUserID == ownerUserID {
			if old := r.backends[backendKey(ownerUserID, d.ID)]; old != nil {
				_ = old.Close()
			}
			delete(r.backends, backendKey(ownerUserID, d.ID))
			continue
		}
		filteredDirs = append(filteredDirs, d)
	}
	r.cfg.Directories = filteredDirs
	for _, d := range dirs {
		d.OwnerUserID = ownerUserID
		d.TeamID = ""
		r.cfg.Directories = append(r.cfg.Directories, d)
		if b := newBackends[backendKey(ownerUserID, d.ID)]; b != nil {
			r.backends[backendKey(ownerUserID, d.ID)] = b
		}
	}
	filteredConnectors := r.cfg.Connectors[:0]
	for _, c := range r.cfg.Connectors {
		if c.OwnerUserID != ownerUserID {
			filteredConnectors = append(filteredConnectors, c)
		}
	}
	r.cfg.Connectors = filteredConnectors
	r.cfg.Connectors = append(r.cfg.Connectors, connectors...)
}

func (r *Registry) DirectoriesForUser(ownerUserID string) []config.Directory {
	viewTeams, _, _ := r.teamAccessForUser(ownerUserID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []config.Directory
	for _, d := range r.cfg.Directories {
		if d.OwnerUserID == ownerUserID || (d.TeamID != "" && viewTeams[d.TeamID]) {
			out = append(out, d)
		}
	}
	return out
}

// DirectoryViewForUser returns one directory plus its open backend when the
// user owns it or has team view access. Returns nil when the directory is
// unknown or not visible to this user. The Backend field is nil when the
// directory exists but its backend failed to open.
func (r *Registry) DirectoryViewForUser(userID, id string) *DirectoryView {
	viewTeams, writeTeams, _ := r.teamAccessForUser(userID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, d := range r.cfg.Directories {
		if d.ID != id {
			continue
		}
		owned := d.OwnerUserID == userID
		if !owned && (d.TeamID == "" || !viewTeams[d.TeamID]) {
			continue
		}
		return &DirectoryView{
			Directory: d,
			Backend:   r.backends[backendKey(d.OwnerUserID, d.ID)],
			CanWrite:  owned || teamCanWriteDir(d, writeTeams),
		}
	}
	return nil
}

func (r *Registry) ConnectorsForUser(ownerUserID string) []config.Connector {
	viewTeams, _, _ := r.teamAccessForUser(ownerUserID)
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []config.Connector
	for _, c := range r.cfg.Connectors {
		if c.OwnerUserID == ownerUserID || (c.TeamID != "" && viewTeams[c.TeamID]) {
			out = append(out, cloneConnector(c))
		}
	}
	return out
}

// teamAccessForUser returns three team-ID sets for a user:
//
//   - view:   every team the user belongs to (any role) — read access.
//   - write:  teams where the user may mutate shared data (owner/admin/member).
//   - manage: teams the user administers (owner/admin) — settings, membership,
//     and (re)scoping directories/connectors.
//
// Viewers appear in view but not write or manage.
func (r *Registry) teamAccessForUser(userID string) (view, write, manage map[string]bool) {
	view = map[string]bool{}
	write = map[string]bool{}
	manage = map[string]bool{}
	if r.accounts == nil || userID == "" {
		return view, write, manage
	}
	teams, err := r.accounts.ListTeamsForUser(context.Background(), userID)
	if err != nil {
		return view, write, manage
	}
	for _, team := range teams {
		view[team.ID] = true
		switch team.Role {
		case account.RoleOwner, account.RoleAdmin:
			write[team.ID] = true
			manage[team.ID] = true
		case account.RoleMember:
			write[team.ID] = true
		}
	}
	return view, write, manage
}

// validateConnectorDirectoriesLocked checks that every directory a connector
// references is reachable by ownerUserID — either owned outright, or team-shared
// with a team the owner can view. When the connector itself is team-scoped
// (teamID != ""), each directory must belong to that same team.
//
// A write connector may freely reference directories the owner can only read
// (a viewer role, or a read-only share): those directories are served
// read-only within the connector (DirectoryView.CanWrite is per directory and
// the MCP layer enforces it), so one connector can mix the owner's writable
// directories with read-only team ones.
//
// viewTeams/writeTeams are the owner's team-access sets, resolved by the caller
// before acquiring the lock so this method performs no I/O.
func (r *Registry) validateConnectorDirectoriesLocked(ownerUserID, teamID string, directoryIDs []string, write bool, viewTeams, writeTeams map[string]bool) error {
	for _, did := range directoryIDs {
		found := false
		for _, d := range r.cfg.Directories {
			if d.ID != did {
				continue
			}
			owned := d.OwnerUserID == ownerUserID
			if !owned && (d.TeamID == "" || !viewTeams[d.TeamID]) {
				continue
			}
			if teamID != "" && d.TeamID != teamID {
				return fmt.Errorf("directory %s is not in connector team scope", did)
			}
			found = true
			break
		}
		if !found {
			return fmt.Errorf("unknown directory: %s", did)
		}
	}
	return nil
}

// removeString returns a new slice with target removed. It must not filter in
// place (list[:0]): connector copies returned by the accessors share the same
// backing array, so mutating it would race with concurrent readers.
func removeString(list []string, target string) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v != target {
			out = append(out, v)
		}
	}
	return out
}

// flushBranchBackendsForDir flushes every cached per-connector branch backend
// for a directory. Each Flush runs syncBase, merging the directory branch
// (main) into the connector branch — so changes just pushed to main (e.g. a
// newly scaffolded feature folder) propagate to active connectors at once.
// Best-effort, and run outside r.mu since Flush does network I/O.
func (r *Registry) flushBranchBackendsForDir(dirOwnerUserID, dirID string) {
	r.mu.RLock()
	var backends []storage.Backend
	for key, b := range r.branchBackends {
		parts := strings.Split(key, "\x00")
		if len(parts) == 4 && parts[0] == dirOwnerUserID && parts[1] == dirID {
			backends = append(backends, b)
		}
	}
	r.mu.RUnlock()
	for _, b := range backends {
		if err := b.Flush(); err != nil {
			logs.Error("flush connector branch for directory %s: %v", dirID, err)
		}
	}
}

// closeBranchBackendsForDirLocked drops every cached branch clone for one
// directory. Call it whenever the directory's main-connector designation
// changes: which connectors branch (and which write the directory branch)
// shifts, so stale clones must not keep flushing to their branches in the
// background. Survivors re-open lazily under the new rule. Caller holds r.mu.
func (r *Registry) closeBranchBackendsForDirLocked(dirOwnerUserID, dirID string) {
	r.closeBranchBackendsLocked(func(parts []string) bool {
		return parts[0] == dirOwnerUserID && parts[1] == dirID
	})
}

// closeBranchBackendsLocked closes and removes every per-connector branch
// backend whose key matches. The key layout is
// dirOwner \x00 dirID \x00 connOwner \x00 connID; match receives those parts.
// Caller must hold r.mu.
func (r *Registry) closeBranchBackendsLocked(match func(parts []string) bool) {
	for key, b := range r.branchBackends {
		parts := strings.Split(key, "\x00")
		if len(parts) != 4 || !match(parts) {
			continue
		}
		_ = b.Close()
		delete(r.branchBackends, key)
	}
}

// Close flushes and closes every open backend. Safe to call once at server
// shutdown.
func (r *Registry) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, b := range r.backends {
		_ = b.Close()
		delete(r.backends, id)
	}
	for id, b := range r.branchBackends {
		_ = b.Close()
		delete(r.branchBackends, id)
	}
	return nil
}

// parseDurationOrZero returns the parsed duration or zero (which downstream
// callers interpret as "use the default").
func parseDurationOrZero(s string) time.Duration {
	if s == "" {
		return 0
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0
	}
	return d
}

func newID() string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	if _, err := crand.Read(b); err != nil {
		// crypto/rand should never fail; fall back to math/rand rather than
		// returning a predictable constant.
		for i := range b {
			b[i] = chars[rand.Intn(len(chars))]
		}
		return string(b)
	}
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

func backendKey(ownerUserID, id string) string {
	return ownerUserID + "\x00" + id
}
