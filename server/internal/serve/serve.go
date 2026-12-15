package serve

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/debkosh/memd/server/internal/account"
	"github.com/debkosh/memd/server/internal/backup"
	"github.com/debkosh/memd/server/internal/doctrine"
	"github.com/debkosh/memd/server/internal/feature"
	"github.com/debkosh/memd/server/internal/logs"
	"github.com/debkosh/memd/server/internal/mcp"
	"github.com/debkosh/memd/server/internal/notifychannel"
	"github.com/debkosh/memd/server/internal/registry"
	"github.com/debkosh/memd/server/internal/syncbucket"
	"github.com/debkosh/memd/server/internal/tunnel"
	"github.com/debkosh/memd/server/internal/ui"
	"github.com/debkosh/memd/server/internal/version"
	"github.com/debkosh/signin"
	"golang.org/x/term"
)

type Options struct {
	Port                     int
	InitDB                   bool
	CreateSuperAdminUsername string
	CreateSuperAdminPassword string
	Stdin                    *os.File
	Stdout                   io.Writer
}

func RunOptions(opts Options) error {
	if opts.Port == 0 {
		opts.Port = 7878
	}
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	ctx := context.Background()
	accountStore, err := openAccountStore(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = accountStore.Close() }()
	if err := ensureAccountDB(ctx, accountStore, opts); err != nil {
		return err
	}

	reg, err := registry.NewAccountBacked(ctx, accountStore)
	if err != nil {
		return fmt.Errorf("load registry: %w", err)
	}

	addr := fmt.Sprintf("127.0.0.1:%d", opts.Port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	baseURL := fmt.Sprintf("http://%s", addr)

	auth, err := signin.New(signin.Config{
		Name: "memd", Users: accountStore.Users, Secret: os.Getenv("MEMD_SESSION_SECRET"), SessionTTL: sessionMaxAge(),
		Log: logs.Info,
	})
	if err != nil {
		return fmt.Errorf("init sign-in: %w", err)
	}
	if auth.Ephemeral() {
		logs.Warn("MEMD_SESSION_SECRET is not set; using an ephemeral session key (logins reset on restart)")
	}
	ui.LoadOIDC(ctx, accountStore, auth)

	features := feature.Builtins()
	live := doctrine.NewLive()
	live.Register(doctrine.GlobalID, "Global doctrine", doctrine.Text)
	feature.RegisterDoctrines(live, features)

	mux := http.NewServeMux()
	mcpSrv := mcp.New(reg, live, features, "memd", version.Value)
	mcpSrv.Mount(mux, "/mcp/")
	mcpSrv.MountHTTP(mux, "/http/")
	uiHandler := ui.New(reg, accountStore, baseURL, auth, live)
	uiHandler.Mount(mux)

	// Sync buckets (synckosh) at /sync, each reached with its token, and the
	// daily removal of old deletes, which stops when memd does.
	syncHandler := syncbucket.New(accountStore)
	syncHandler.Mount(mux)
	syncCtx, syncStop := context.WithCancel(context.Background())
	defer syncStop()
	syncHandler.Start(syncCtx)

	// Notification channels at /notify (ntfy's protocol, each reached with its
	// token), and the hourly removal of messages older than a day.
	notifyHandler := notifychannel.New(accountStore)
	notifyHandler.Mount(mux)
	notifyHandler.Start(syncCtx)

	// The reverse-tunnel rendezvous (termulaa rc) is on by default and toggled
	// at runtime by a super admin (the setting persists in app_settings, so it
	// survives deploys with no server access needed). Effective-state
	// precedence: the MEMD_RC=0 environment kill switch always wins (FromEnv
	// returns nil, as it also does when no token key can be derived — the
	// feature then reports itself unavailable), then the stored super-admin
	// setting, then the default of ON when nothing has been stored yet. When
	// running, its management endpoints join the normal mux, while viewer
	// traffic — the dedicated view host, or /rc/t/<agent>/ paths in path mode
	// — is split off to the tunnel proxy BEFORE memd's security headers (the
	// proxied terminal ships its own; memd's CSP would break its UI) and
	// before the body cap, which would sever long-lived streams.
	rc := tunnel.FromEnv(func(w http.ResponseWriter, r *http.Request) (tunnel.User, bool) {
		id, username, ok := uiHandler.SessionUser(w, r)
		return tunnel.User{ID: id, Name: username}, ok
	})
	if rc != nil {
		if stored, ok, err := accountStore.GetRCSettings(ctx); err != nil {
			logs.Warn("rc: read stored setting: %v (leaving reverse tunnel on)", err)
		} else if ok && !stored.Enabled {
			rc.SetEnabled(false)
		}
		rc.Mount(mux)
		switch {
		case !rc.Enabled():
			logs.Info("reverse tunnel mounted but disabled by super-admin setting (enable it in the admin console)")
		case rc.ViewHost() != "":
			logs.Info("reverse tunnel enabled (host mode, view host %s)", rc.ViewHost())
		default:
			logs.Info("reverse tunnel enabled (path mode, /rc/t/)")
		}
	}
	// Hand the UI the runtime control (nil when the feature cannot run) plus
	// the reasons, for the admin console and the /api/session capability flag
	// the dashboard's termulaa section keys off.
	var rcCtl ui.RCController
	if rc != nil {
		rcCtl = rc
	}
	uiHandler.SetRC(rcCtl, tunnel.KillSwitchActive(), tunnel.KeyAvailable())

	// Encrypted daily backup of memd.db to a Git repository, configured by a
	// super admin in the admin console. The scheduler gets its own context:
	// ctx is rebound to the signal context below, and the loop must outlive
	// that assignment and stop only at shutdown (next to reg.Close()).
	backupStop := func() {}
	if backupRunner, err := backup.New(accountStore, backup.Options{}); err != nil {
		logs.Warn("backup: %v; built-in backups unavailable", err)
	} else {
		uiHandler.SetBackup(backupRunner)
		var backupCtx context.Context
		backupCtx, backupStop = context.WithCancel(context.Background())
		backupRunner.Start(backupCtx)
		switch settings, _, err := accountStore.GetBackupSettings(ctx); {
		case err != nil:
			logs.Warn("backup: read settings: %v", err)
		case !backupRunner.Supported():
			logs.Info("backup unsupported: the account database is in-memory")
		case !settings.Enabled:
			logs.Info("backup disabled (configure it in the admin console)")
		default:
			logs.Info("backup scheduled daily at %s UTC branch=%s", settings.DailyAtUTC, settings.Branch)
		}
	}

	fmt.Fprintf(opts.Stdout, "memd web UI:  %s\n", baseURL)
	fmt.Fprintln(opts.Stdout, "Press Ctrl-C to stop.")
	logs.Info("memd %s started on %s", version.Value, baseURL)
	for _, d := range reg.Directories() {
		logs.Info("loaded directory %q (id=%s, backend=%s)", d.Name, d.ID, d.Backend)
	}
	for _, c := range reg.Connectors() {
		logs.Info("loaded connector %q (id=%s)", c.Name, c.ID)
	}

	var handler http.Handler = withSecurityHeaders(withMaxBody(mux, maxRequestBody))
	if rc != nil {
		handler = rc.SplitViewer(handler)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20, // 1 MiB
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case <-ctx.Done():
		fmt.Fprintln(opts.Stdout, "\nshutting down…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		backupStop()
		if err := reg.Close(); err != nil {
			logs.Warn("registry close: %v", err)
		}
		return shutdownErr
	case err := <-errCh:
		backupStop()
		if err := reg.Close(); err != nil {
			logs.Warn("registry close: %v", err)
		}
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}
}

// maxRequestBody caps the size of any single request body. It is generous
// enough for large memory writes while preventing a client from streaming an
// unbounded body into memory.
const maxRequestBody = 32 << 20 // 32 MiB

// withMaxBody wraps every request body in an http.MaxBytesReader so handlers
// that decode the body can never be forced to read more than limit bytes.
func withMaxBody(next http.Handler, limit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

// contentSecurityPolicy is intentionally tight: everything the UI loads is
// same-origin. 'unsafe-eval' is required because Alpine.js evaluates its
// directive expressions via the Function constructor; 'unsafe-inline' covers
// Alpine's style/class attribute bindings. frame-ancestors and base-uri lock
// out clickjacking and base-tag hijacking.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self' 'unsafe-eval'; " +
	"style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; " +
	"connect-src 'self'; " +
	"object-src 'none'; " +
	"frame-ancestors 'none'; " +
	"base-uri 'none'"

// withSecurityHeaders adds defence-in-depth headers to every response: a
// content-security policy, MIME-sniffing and framing protections, and a
// conservative referrer policy.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

// sessionMaxAge is the absolute session-lifetime cap, overridable via
// MEMD_SESSION_MAX_AGE (a Go duration like "12h"). Defaults to 24h.
func sessionMaxAge() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("MEMD_SESSION_MAX_AGE")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
		logs.Warn("invalid MEMD_SESSION_MAX_AGE %q; using default", raw)
	}
	return 24 * time.Hour
}

func openAccountStore(ctx context.Context) (*account.Store, error) {
	cfg, err := account.ConfigFromEnv()
	if err != nil {
		return nil, fmt.Errorf("account database config: %w", err)
	}
	store, err := account.Open(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open account database: %w", err)
	}
	return store, nil
}

func ensureAccountDB(ctx context.Context, store *account.Store, opts Options) error {
	reader := bufio.NewReader(opts.Stdin)
	initialized, err := store.IsInitialized(ctx)
	if err != nil {
		return fmt.Errorf("check account database: %w", err)
	}

	createdRequestedAdmin := false
	if !initialized {
		fmt.Fprintf(opts.Stdout, "memd account database is not initialized (%s).\n", databaseDescription(store.Config()))
		shouldInit := opts.InitDB
		if !shouldInit {
			if !isInteractive(opts.Stdin) {
				return fmt.Errorf("account database is not initialized; run `memd serve --init-db` from a terminal or set MEMD_INIT_DB=1")
			}
			yes, err := confirm(reader, opts.Stdout, "Initialize it now? [y/N] ")
			if err != nil {
				return err
			}
			shouldInit = yes
		}
		if !shouldInit {
			return account.ErrNotInitialized
		}
		if err := store.Init(ctx); err != nil {
			return fmt.Errorf("initialize account database: %w", err)
		}
		fmt.Fprintln(opts.Stdout, "Initialized account database.")
		if opts.CreateSuperAdminUsername != "" {
			if err := createSuperAdminFromOptions(ctx, store, reader, opts); err != nil {
				return err
			}
			createdRequestedAdmin = true
		} else {
			if err := promptInitialSuperAdmin(ctx, store, reader, opts); err != nil {
				return err
			}
		}
	}
	if initialized {
		if err := store.Init(ctx); err != nil {
			return fmt.Errorf("migrate account database: %w", err)
		}
	}

	if opts.CreateSuperAdminUsername != "" && !createdRequestedAdmin {
		if err := createSuperAdminFromOptions(ctx, store, reader, opts); err != nil {
			return err
		}
	}

	hasAdmin, err := store.HasSuperAdmin(ctx)
	if err != nil {
		return fmt.Errorf("check super admin: %w", err)
	}
	if !hasAdmin {
		if !isInteractive(opts.Stdin) && opts.CreateSuperAdminUsername == "" {
			return fmt.Errorf("account database has no super admin; start from a terminal or pass --create-super-admin with MEMD_CREATE_SUPER_ADMIN_PASSWORD")
		}
		if err := promptInitialSuperAdmin(ctx, store, reader, opts); err != nil {
			return err
		}
	}
	return nil
}

func createSuperAdminFromOptions(ctx context.Context, store *account.Store, reader *bufio.Reader, opts Options) error {
	username := strings.TrimSpace(opts.CreateSuperAdminUsername)
	if username == "" {
		return nil
	}
	password := opts.CreateSuperAdminPassword
	if password == "" {
		var err error
		password, err = promptPassword(reader, opts)
		if err != nil {
			return err
		}
	}
	user, err := store.CreateSuperAdmin(ctx, username, password)
	if err != nil {
		return fmt.Errorf("create super admin %q: %w", username, err)
	}
	fmt.Fprintf(opts.Stdout, "Created super admin %q (id=%s).\n", user.Username, user.ID)
	return nil
}

func promptInitialSuperAdmin(ctx context.Context, store *account.Store, reader *bufio.Reader, opts Options) error {
	if !isInteractive(opts.Stdin) && opts.CreateSuperAdminUsername == "" {
		return fmt.Errorf("cannot prompt for the initial super admin without a terminal")
	}
	username := strings.TrimSpace(opts.CreateSuperAdminUsername)
	var err error
	if username == "" {
		username, err = promptLine(reader, opts.Stdout, "Super admin username: ")
		if err != nil {
			return err
		}
	}
	password := opts.CreateSuperAdminPassword
	if password == "" {
		password, err = promptPassword(reader, opts)
		if err != nil {
			return err
		}
	}
	user, err := store.CreateSuperAdmin(ctx, username, password)
	if err != nil {
		return fmt.Errorf("create initial super admin: %w", err)
	}
	fmt.Fprintf(opts.Stdout, "Created initial super admin %q (id=%s).\n", user.Username, user.ID)
	return nil
}

func promptPassword(reader *bufio.Reader, opts Options) (string, error) {
	if !isInteractive(opts.Stdin) {
		return "", fmt.Errorf("super admin password is required; pass --super-admin-password or set MEMD_CREATE_SUPER_ADMIN_PASSWORD")
	}
	first, err := readSecret(opts.Stdin, opts.Stdout, "Super admin password: ")
	if err != nil {
		return "", err
	}
	second, err := readSecret(opts.Stdin, opts.Stdout, "Confirm password: ")
	if err != nil {
		return "", err
	}
	if first != second {
		return "", fmt.Errorf("passwords do not match")
	}
	if strings.TrimSpace(first) == "" {
		return "", fmt.Errorf("password is required")
	}
	_ = reader
	return first, nil
}

func readSecret(in *os.File, out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	b, err := term.ReadPassword(int(in.Fd()))
	fmt.Fprintln(out)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func confirm(reader *bufio.Reader, out io.Writer, prompt string) (bool, error) {
	line, err := promptLine(reader, out, prompt)
	if err != nil {
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

func promptLine(reader *bufio.Reader, out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func isInteractive(f *os.File) bool {
	return f != nil && term.IsTerminal(int(f.Fd()))
}

func databaseDescription(cfg account.DBConfig) string {
	if cfg.SQLitePath != "" {
		return cfg.SQLitePath
	}
	return cfg.Driver
}
