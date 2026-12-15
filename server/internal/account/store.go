package account

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/debkosh/memd/server/internal/config"
	"github.com/debkosh/signin"
	_ "modernc.org/sqlite"
)

const (
	EnvDatabaseURL = "MEMD_DATABASE_URL"

	RoleOwner  = "owner"
	RoleAdmin  = "admin"
	RoleMember = "member"
	RoleViewer = "viewer"
)

var (
	ErrNotInitialized     = errors.New("account database is not initialized")
	ErrInvalidCredentials = signin.ErrInvalidCredentials
	ErrAlreadyExists      = signin.ErrAlreadyExists
	ErrNotFound           = signin.ErrNotFound
	ErrForbidden          = errors.New("forbidden")
)

type DBConfig struct {
	Driver     string
	DSN        string
	Source     string
	SQLitePath string
}

type Store struct {
	*signin.Users
	db  *sql.DB
	cfg DBConfig
}

// Users, their local passwords and their sign-in identities are kept by
// signin, in this database.
type (
	User            = signin.User
	CreateUserInput = signin.CreateUserInput
	OIDCIdentity    = signin.OIDCIdentity
)

type Team struct {
	ID              string
	Name            string
	Slug            string
	CreatedByUserID string
	Role            string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type TeamMember struct {
	TeamID      string
	UserID      string
	Username    string
	DisplayName string
	Role        string
	CreatedAt   time.Time
}

type CreateTeamInput struct {
	Name        string
	Slug        string
	OwnerUserID string
}

type CreateTeamInviteInput struct {
	TeamID          string
	CreatedByUserID string
	Role            string
	ExpiresAt       *time.Time
	MaxUses         *int
}

type TeamInvite struct {
	ID              string
	TeamID          string
	Role            string
	MaxUses         *int
	UseCount        int
	ExpiresAt       *time.Time
	RevokedAt       *time.Time
	CreatedByUserID string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type CreatedTeamInvite struct {
	Invite TeamInvite
	Token  string
}

func ConfigFromEnv() (DBConfig, error) {
	raw := strings.TrimSpace(os.Getenv(EnvDatabaseURL))
	if raw == "" {
		return DefaultConfig()
	}
	return ParseDatabaseURL(raw)
}

func DefaultConfig() (DBConfig, error) {
	dir, err := config.Dir()
	if err != nil {
		return DBConfig{}, err
	}
	path := filepath.Join(dir, "memd.db")
	return DBConfig{
		Driver:     "sqlite",
		DSN:        sqliteDSNForPath(path),
		Source:     "default",
		SQLitePath: path,
	}, nil
}

func ParseDatabaseURL(raw string) (DBConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultConfig()
	}
	u, err := url.Parse(raw)
	if err == nil && u.Scheme != "" {
		switch u.Scheme {
		case "sqlite":
			path := u.Path
			if path == "" && u.Host != "" {
				path = u.Host
			}
			if path == "" || path == ":memory:" {
				return DBConfig{Driver: "sqlite", DSN: sqliteDefaults("file::memory:"), Source: EnvDatabaseURL}, nil
			}
			if u.Host != "" && strings.HasPrefix(u.Path, "/") {
				path = string(filepath.Separator) + filepath.Join(u.Host, u.Path)
			}
			dsn := sqliteDSNForPath(path)
			if u.RawQuery != "" {
				dsn = strings.TrimSuffix(dsn, sqliteDefaultQuery()) + "?" + u.RawQuery
				dsn = sqliteDefaults(dsn)
			}
			return DBConfig{Driver: "sqlite", DSN: dsn, Source: EnvDatabaseURL, SQLitePath: path}, nil
		case "file":
			path := u.Path
			return DBConfig{Driver: "sqlite", DSN: sqliteDefaults(raw), Source: EnvDatabaseURL, SQLitePath: path}, nil
		case "postgres", "postgresql", "mysql":
			return DBConfig{Driver: u.Scheme, DSN: raw, Source: EnvDatabaseURL}, nil
		default:
			return DBConfig{}, fmt.Errorf("unsupported database URL scheme %q", u.Scheme)
		}
	}
	return DBConfig{
		Driver:     "sqlite",
		DSN:        sqliteDSNForPath(raw),
		Source:     EnvDatabaseURL,
		SQLitePath: raw,
	}, nil
}

func Open(ctx context.Context, cfg DBConfig) (*Store, error) {
	if cfg.Driver == "" {
		cfg.Driver = "sqlite"
	}
	if cfg.Driver != "sqlite" {
		return nil, fmt.Errorf("database driver %q is not linked in this build; only sqlite is currently supported", cfg.Driver)
	}
	if cfg.SQLitePath != "" && cfg.SQLitePath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(cfg.SQLitePath), 0o700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", cfg.DSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{Users: signin.NewUsers(db), db: db, cfg: cfg}, nil
}

func (s *Store) Config() DBConfig {
	return s.cfg
}

func (s *Store) Close() error {
	return s.db.Close()
}

// VacuumInto writes a compact, consistent snapshot of the live database to
// dest using SQLite's VACUUM INTO. The snapshot is a plain (non-WAL) database
// file that can be opened independently; the live database is not locked for
// writers beyond the snapshot's read transaction. dest must not already exist.
func (s *Store) VacuumInto(ctx context.Context, dest string) error {
	if s.cfg.SQLitePath == "" || s.cfg.SQLitePath == ":memory:" {
		return errors.New("snapshot requires a file-backed sqlite database")
	}
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("snapshot destination %s already exists", dest)
	}
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, dest); err != nil {
		return fmt.Errorf("vacuum into: %w", err)
	}
	return nil
}

func (s *Store) IsInitialized(ctx context.Context) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&n); err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	var version int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(max(version), 0) FROM schema_migrations`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return version >= 1, err
}

func (s *Store) Init(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	for _, stmt := range schemaStatements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	// Bring older databases up to date: OIDC users are keyed by issuer+subject.
	if err := ensureUserColumns(ctx, tx); err != nil {
		return err
	}
	if err := ensureUserDirectoryColumns(ctx, tx); err != nil {
		return err
	}
	if err := ensureUserConnectorColumns(ctx, tx); err != nil {
		return err
	}
	if err := ensureSyncBucketColumns(ctx, tx); err != nil {
		return err
	}
	if err := ensureSyncItemIdentity(ctx, tx); err != nil {
		return err
	}
	if err := backfillUserIssuerFromSettings(ctx, tx); err != nil {
		return err
	}
	if err := ensureConnectorDirectoryOwnerColumn(ctx, tx); err != nil {
		return err
	}
	if err := backfillUserProviderID(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_users_subject`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_users_oidc_identity`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_users_oidc_provider_identity ON users(provider_id, subject) WHERE subject IS NOT NULL AND subject != '' AND provider_id != ''`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (?, ?)`, latestSchemaVersion, nowString()); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureUserColumns adds OIDC columns to the users table when upgrading an
// existing database. SQLite's ALTER TABLE ADD COLUMN errors if the column
// already exists, so we probe the current columns first.
func ensureUserColumns(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "users")
	if err != nil {
		return err
	}
	if !cols["email"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE users ADD COLUMN email TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !cols["issuer"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE users ADD COLUMN issuer TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !cols["subject"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE users ADD COLUMN subject TEXT`); err != nil {
			return err
		}
	}
	if !cols["provider_id"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE users ADD COLUMN provider_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// ensureConnectorDirectoryOwnerColumn rebuilds user_connector_directories so
// each row carries the directory's owner. Before this, the foreign key assumed
// the connector owner also owned every attached directory, which rejected
// connectors that include a teammate's shared directory. SQLite cannot alter a
// foreign key in place, so the table is rebuilt; all pre-existing rows are
// self-owned by definition (cross-owner rows could never be inserted).
func ensureConnectorDirectoryOwnerColumn(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "user_connector_directories")
	if err != nil {
		return err
	}
	if cols["directory_owner_user_id"] {
		return nil
	}
	stmts := []string{
		`CREATE TABLE user_connector_directories_v7 (
			owner_user_id TEXT NOT NULL,
			connector_id TEXT NOT NULL,
			directory_id TEXT NOT NULL,
			directory_owner_user_id TEXT NOT NULL,
			PRIMARY KEY (owner_user_id, connector_id, directory_id),
			FOREIGN KEY (owner_user_id, connector_id) REFERENCES user_connectors(owner_user_id, id) ON DELETE CASCADE,
			FOREIGN KEY (directory_owner_user_id, directory_id) REFERENCES user_directories(owner_user_id, id) ON DELETE CASCADE
		)`,
		// Copy only rows that still satisfy referential integrity: databases
		// that ever ran without enforced foreign keys can hold orphaned
		// mappings, and re-inserting one would fail the new constraints and
		// abort startup. Orphans reference deleted connectors/directories, so
		// dropping them is the correct outcome.
		`INSERT INTO user_connector_directories_v7(owner_user_id, connector_id, directory_id, directory_owner_user_id)
		 SELECT s.owner_user_id, s.connector_id, s.directory_id, s.owner_user_id
		   FROM user_connector_directories s
		  WHERE EXISTS (SELECT 1 FROM user_connectors c
		                 WHERE c.owner_user_id = s.owner_user_id AND c.id = s.connector_id)
		    AND EXISTS (SELECT 1 FROM user_directories d
		                 WHERE d.owner_user_id = s.owner_user_id AND d.id = s.directory_id)`,
		`DROP TABLE user_connector_directories`,
		`ALTER TABLE user_connector_directories_v7 RENAME TO user_connector_directories`,
	}
	for _, s := range stmts {
		if _, err := tx.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// backfillUserProviderID introduces the provider-slot identity key. OIDC users
// were previously keyed on (issuer URL, subject), so renaming the IdP's domain
// orphaned every account. A stable provider id is minted once for the
// configured provider and adopted by existing OIDC users; from then on the
// issuer URL is display/audit data only. When two users share a subject (an
// orphan plus its accidental re-provision), the oldest account — the one that
// accumulated data — wins the identity; the newer duplicate is left unlinked
// for the admin to disable.
func backfillUserProviderID(ctx context.Context, tx *sql.Tx) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, settingKeyOIDC).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings OIDCSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return err
	}
	if settings.IssuerURL == "" {
		return nil
	}
	if settings.ProviderID == "" {
		settings.ProviderID = newID("idp")
		data, err := json.Marshal(settings)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE app_settings SET value = ?, updated_at = ? WHERE key = ?`, string(data), nowString(), settingKeyOIDC); err != nil {
			return err
		}
	}
	// Pick one winner per subject — the oldest account, the one that
	// accumulated data — with a standalone SELECT, then update by explicit id.
	// A single UPDATE with a correlated subquery is not safe here: whether the
	// subquery sees rows already updated in the same statement is
	// order-dependent, and on databases holding duplicate identities it
	// assigned the provider id to both rows and failed the unique index below.
	// The NOT EXISTS keeps the pass idempotent: once a subject's winner is
	// linked, a later boot must not promote the still-unlinked duplicate into
	// the same (provider_id, subject) slot.
	rows, err := tx.QueryContext(ctx, `
		SELECT v.id FROM users v
		 WHERE v.provider_id = '' AND v.issuer != '' AND v.subject IS NOT NULL AND v.subject != ''
		   AND NOT EXISTS (SELECT 1 FROM users w
		                    WHERE w.provider_id = ? AND w.subject = v.subject)
		   AND v.id = (SELECT w.id FROM users w
		                WHERE w.subject = v.subject AND w.provider_id = '' AND w.issuer != ''
		                ORDER BY w.created_at, w.id LIMIT 1)`, settings.ProviderID)
	if err != nil {
		return err
	}
	var winners []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		winners = append(winners, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range winners {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET provider_id = ? WHERE id = ?`, settings.ProviderID, id); err != nil {
			return err
		}
	}
	return nil
}

func ensureUserDirectoryColumns(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "user_directories")
	if err != nil {
		return err
	}
	if !cols["git_auth_username"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_directories ADD COLUMN git_auth_username TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !cols["git_auth_token"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_directories ADD COLUMN git_auth_token TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !cols["owner_connector_id"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_directories ADD COLUMN owner_connector_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !cols["features"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_directories ADD COLUMN features TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if !cols["share_mode"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_directories ADD COLUMN share_mode TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

func ensureUserConnectorColumns(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "user_connectors")
	if err != nil {
		return err
	}
	if !cols["attach_teams"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE user_connectors ADD COLUMN attach_teams TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// ensureSyncBucketColumns adds the readable token to sync buckets made while
// only its hash was kept. Those keep an empty token until given a new one.
func ensureSyncBucketColumns(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "sync_buckets")
	if err != nil {
		return err
	}
	if !cols["token"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE sync_buckets ADD COLUMN token TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// ensureSyncItemIdentity gives sync_items its identity column (schema v13) and
// the index of live items by identity, which a push looks a new item up in.
func ensureSyncItemIdentity(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "sync_items")
	if err != nil {
		return err
	}
	if !cols["identity"] {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE sync_items ADD COLUMN identity TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_sync_items_identity
		ON sync_items(bucket, collection, identity) WHERE identity != '' AND deleted = 0`)
	return err
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func backfillUserIssuerFromSettings(ctx context.Context, tx *sql.Tx) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM app_settings WHERE key = ?`, settingKeyOIDC).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var settings OIDCSettings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return err
	}
	issuer := strings.TrimRight(strings.TrimSpace(settings.IssuerURL), "/")
	if issuer == "" {
		return nil
	}
	_, err = tx.ExecContext(ctx, `UPDATE users SET issuer = ? WHERE issuer = '' AND subject IS NOT NULL AND subject != ''`, issuer)
	return err
}

func (s *Store) CreateTeam(ctx context.Context, in CreateTeamInput) (Team, error) {
	if ok, err := s.IsInitialized(ctx); err != nil || !ok {
		if err != nil {
			return Team{}, err
		}
		return Team{}, ErrNotInitialized
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Team{}, errors.New("team name is required")
	}
	if err := s.EnsureRegularActiveUser(ctx, in.OwnerUserID); err != nil {
		return Team{}, err
	}
	slug := slugify(in.Slug)
	if slug == "" {
		slug = slugify(name)
	}
	if slug == "" {
		return Team{}, errors.New("team slug is required")
	}
	now := nowString()
	team := Team{ID: newID("team"), Name: name, Slug: slug, CreatedByUserID: in.OwnerUserID, CreatedAt: mustParseTime(now), UpdatedAt: mustParseTime(now)}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Team{}, err
	}
	defer rollback(tx)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO teams(id, name, slug, created_by_user_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`, team.ID, team.Name, team.Slug, in.OwnerUserID, now, now)
	if err != nil {
		if isUniqueErr(err) {
			return Team{}, ErrAlreadyExists
		}
		return Team{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO team_members(team_id, user_id, role, created_at, created_by_user_id)
		VALUES (?, ?, ?, ?, ?)`, team.ID, in.OwnerUserID, RoleOwner, now, in.OwnerUserID); err != nil {
		return Team{}, err
	}
	return team, tx.Commit()
}

func (s *Store) AddTeamMember(ctx context.Context, teamID, userID, role, actorUserID string) error {
	if !validRole(role) {
		return fmt.Errorf("invalid team role %q", role)
	}
	if err := s.EnsureRegularActiveUser(ctx, userID); err != nil {
		return err
	}
	if err := s.canAddTeamMember(ctx, teamID, actorUserID, role); err != nil {
		return err
	}
	now := nowString()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO team_members(team_id, user_id, role, created_at, created_by_user_id)
		VALUES (?, ?, ?, ?, ?)`, teamID, userID, role, now, actorUserID)
	if err != nil && isUniqueErr(err) {
		return ErrAlreadyExists
	}
	return err
}

func (s *Store) ListTeams(ctx context.Context) ([]Team, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, slug, created_by_user_id, created_at, updated_at FROM teams ORDER BY lower(name)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Team
	for rows.Next() {
		var t Team
		var created, updated string
		if err := rows.Scan(&t.ID, &t.Name, &t.Slug, &t.CreatedByUserID, &created, &updated); err != nil {
			return nil, err
		}
		t.CreatedAt = mustParseTime(created)
		t.UpdatedAt = mustParseTime(updated)
		out = append(out, t)
	}
	return out, rows.Err()
}

func sqliteDSNForPath(path string) string {
	if path == ":memory:" {
		return sqliteDefaults("file::memory:")
	}
	u := url.URL{Scheme: "file", Path: path}
	return sqliteDefaults(u.String())
}

func sqliteDefaultQuery() string {
	return "?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
}

func sqliteDefaults(dsn string) string {
	defaults := []struct {
		present string
		value   string
	}{
		{"busy_timeout(", "_pragma=busy_timeout(5000)"},
		{"foreign_keys(", "_pragma=foreign_keys(1)"},
		{"journal_mode(", "_pragma=journal_mode(WAL)"},
		{"synchronous(", "_pragma=synchronous(NORMAL)"},
		{"_txlock=", "_txlock=immediate"},
	}
	add := make([]string, 0, len(defaults))
	lowerDSN := strings.ToLower(dsn)
	for _, item := range defaults {
		if strings.Contains(lowerDSN, item.present) {
			continue
		}
		add = append(add, item.value)
	}
	if len(add) == 0 {
		return dsn
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + strings.Join(add, "&")
}

func normalizeUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

var slugCleanup = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = slugCleanup.ReplaceAllString(s, "-")
	return strings.Trim(s, "-")
}

func validRole(role string) bool {
	switch role {
	case RoleOwner, RoleAdmin, RoleMember, RoleViewer:
		return true
	default:
		return false
	}
}

func newID(prefix string) string {
	raw := make([]byte, 10)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	enc := base32.StdEncoding.WithPadding(base32.NoPadding)
	return prefix + "_" + strings.ToLower(enc.EncodeToString(raw))
}

func nowString() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func mustParseTime(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		panic(err)
	}
	return t
}

func parseOptionalTime(raw sql.NullString) *time.Time {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	t := mustParseTime(raw.String)
	return &t
}

type userScanner interface {
	Scan(dest ...any) error
}

func isUniqueErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "constraint") && strings.Contains(msg, "unique")
}

func rollback(tx *sql.Tx) {
	_ = tx.Rollback()
}
