# Self-Hosting memd

This playbook describes one conservative way to run `memd serve` on a Linux
server behind nginx and HTTPS. It keeps the application source, releases, and
runtime data in one owned tree while leaving service management and TLS at the
system boundary.

The examples use placeholders. Replace:

| Placeholder | Meaning |
|-------------|---------|
| `<app-user>` | Unix user that owns and runs memd, for example `memd` |
| `<app-root>` | Deployment root, for example `/home/<app-user>/hosted/memd` |
| `<repo-url>` | Git URL for the memd repository |
| `<domain>` | Public hostname, for example `memd.example.com` |
| `<port>` | Local memd port, for example `7878` |

## Target Layout

```
<app-root>/
  repo/              # source checkout
  releases/
    current/         # current binary
    previous/        # one rollback binary, consumed by rollback.sh
  current -> releases/current
  runtime/
    data/            # sqlite DB, XDG config, git working copies
    env              # service environment; chmod 600
    logs/            # optional app-owned logs
  nginx/
    <domain>.conf    # nginx site config source
  deploy.sh
  rollback.sh
```

`repo/build/ci-deploy.sh` and `repo/build/ci-setup.sh` add GitHub Actions deploys
on top of this layout; see "CI Deploys From GitHub" below.

`repo/` is build input. `runtime/` is persistent state and should be backed up.
`releases/current/memd` is the stable executable path used by systemd.

## Create The Service User

Run as an admin user with `sudo`:

```bash
sudo adduser --disabled-password --gecos "" --shell /bin/bash <app-user>
```

This creates a normal Unix account with a home directory and bash shell, but no
password login. Operators can enter it with:

```bash
sudo -iu <app-user>
```

Do not add the service user to `sudo` unless you intentionally want it to manage
system services.

## Clone And Prepare

Become the service user:

```bash
sudo -iu <app-user>
```

Create the deployment tree:

```bash
mkdir -p <app-root>/{releases/current,releases/previous,runtime/data,runtime/logs,nginx}
cd <app-root>
git clone <repo-url> repo
ln -sfn <app-root>/releases/current <app-root>/current
```

Create the service environment:

```bash
openssl rand -base64 48
nano <app-root>/runtime/env
```

Use the random value as `MEMD_SESSION_SECRET`:

```bash
XDG_CONFIG_HOME=<app-root>/runtime/data/xdg-config
MEMD_DATABASE_URL=sqlite:///<app-root>/runtime/data/memd.db
MEMD_SESSION_SECRET=<random-secret>
MEMD_SESSION_MAX_AGE=168h
```

For private Git-backed memory directories, prefer HTTPS remotes and personal
access tokens with repo access. Users enter their Git username and PAT when they
add the Git directory in the memd UI. Do not commit PATs, put them in clone URLs
saved to shared docs, or rely on SSH keys for end-user deployments. SSH keys are
difficult to provision, rotate, and scope consistently across users. OAuth-based
Git-provider integrations may replace this manual PAT setup later.

For GitHub, use a fine-grained personal access token where possible:

1. Open GitHub Settings → Developer settings → Personal access tokens →
   Fine-grained tokens → Generate new token.
2. Set a name and expiration, choose the resource owner, and select only the
   memory repository.
3. Set repository **Contents** to **Read and write**. Leave unrelated
   permissions unset.
4. Paste the token and GitHub username into memd, then run **Test connection**.
   The check verifies read access, local commit/write behavior, and push/delete
   of a temporary branch for PR/MR-style workflows.

Organization-owned repositories may require token approval or SAML
authorization. Protected branches can still block memd's normal direct push to
the configured branch, even when the temporary branch check passes.

For GitLab, use a project access token where available, or a personal access
token otherwise. Grant `write_repository`, use the token as the password, and
enter any non-empty username such as `oauth2`. GitLab protected branches and
push rules still apply to memd's configured branch.

Lock down the environment file:

```bash
chmod 600 <app-root>/runtime/env
```

## Deploy Script

Create `<app-root>/deploy.sh`:

```bash
#!/usr/bin/env bash
set -euo pipefail

APP_ROOT="<app-root>"
REPO="$APP_ROOT/repo"
RELEASES="$APP_ROOT/releases"
CURRENT="$RELEASES/current"
PREVIOUS="$RELEASES/previous"

cd "$REPO"

bash build/build.sh clean
bash build/build.sh host

mapfile -t binaries < <(find "$REPO/dist/linux" -maxdepth 1 -type f -name 'memd-amd64-*' | sort)

if [[ "${#binaries[@]}" -ne 1 ]]; then
  echo "expected exactly one linux amd64 memd binary, found ${#binaries[@]}" >&2
  printf '%s\n' "${binaries[@]}" >&2
  exit 1
fi

binary="${binaries[0]}"

mkdir -p "$CURRENT" "$PREVIOUS"

if [[ -x "$CURRENT/memd" ]]; then
  cp "$CURRENT/memd" "$PREVIOUS/memd"
  [[ -f "$CURRENT/release.txt" ]] && cp "$CURRENT/release.txt" "$PREVIOUS/release.txt"
fi

cp "$binary" "$CURRENT/memd.new"
chmod 755 "$CURRENT/memd.new"
mv "$CURRENT/memd.new" "$CURRENT/memd"

ln -sfn "$CURRENT" "$APP_ROOT/current"

{
  echo "deployed_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "git_sha=$(git rev-parse --short HEAD 2>/dev/null || true)"
  echo "source_binary=$binary"
} > "$CURRENT/release.txt"

echo "deployed memd"
cat "$CURRENT/release.txt"
```

Make it executable and deploy the first build:

```bash
chmod +x <app-root>/deploy.sh
<app-root>/deploy.sh
```

## Rollback Script

Create `<app-root>/rollback.sh`:

```bash
#!/usr/bin/env bash
set -euo pipefail

APP_ROOT="<app-root>"
RELEASES="$APP_ROOT/releases"
CURRENT="$RELEASES/current"
PREVIOUS="$RELEASES/previous"

if [[ ! -x "$PREVIOUS/memd" ]]; then
  echo "no previous release available; rollback already used or no previous deployment exists" >&2
  exit 1
fi

if [[ ! -d "$CURRENT" ]]; then
  echo "current release directory is missing: $CURRENT" >&2
  exit 1
fi

cp "$PREVIOUS/memd" "$CURRENT/memd.rollback"
chmod 755 "$CURRENT/memd.rollback"
mv "$CURRENT/memd.rollback" "$CURRENT/memd"

if [[ -f "$PREVIOUS/release.txt" ]]; then
  cp "$PREVIOUS/release.txt" "$CURRENT/release.txt"
else
  {
    echo "rolled_back_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    echo "source=previous"
  } > "$CURRENT/release.txt"
fi

rm -f "$PREVIOUS/memd" "$PREVIOUS/release.txt"

echo "rolled back memd"
echo "previous release consumed; another rollback is not available"
cat "$CURRENT/release.txt"
```

Make it executable:

```bash
chmod +x <app-root>/rollback.sh
```

Rollback changes the binary only. Restart the service separately after rollback.

## Systemd Service

Exit back to the admin user and create `/etc/systemd/system/memd.service`:

```ini
[Unit]
Description=memd server
After=network-online.target
Wants=network-online.target

[Service]
User=<app-user>
Group=<app-user>
WorkingDirectory=<app-root>/repo
EnvironmentFile=<app-root>/runtime/env
ExecStart=<app-root>/current/memd serve --port <port>
Restart=on-failure
RestartSec=3

[Install]
WantedBy=multi-user.target
```

Enable it:

```bash
sudo systemctl daemon-reload
sudo systemctl enable memd
```

## First Database Bootstrap

Initialize the account database once from an interactive shell as the service
user. This lets memd prompt for the first super-admin password without putting
it in a process list or shell history:

```bash
sudo -iu <app-user>
set -a
source <app-root>/runtime/env
set +a
<app-root>/current/memd serve --init-db --create-super-admin <admin-username>
```

After memd prints the local web UI URL, press `Ctrl-C`. Then start the service:

```bash
exit
sudo systemctl start memd
sudo systemctl status memd --no-pager
```

Verify the local listener:

```bash
curl -I http://127.0.0.1:<port>
```

## Nginx And TLS

Install nginx and Certbot's nginx plugin:

```bash
sudo apt update
sudo apt install -y nginx certbot python3-certbot-nginx
```

Create `<app-root>/nginx/<domain>.conf`:

```nginx
server {
    listen 80;
    server_name <domain>;

    # nginx leaves proxied responses uncompressed by default; memd's web apps
    # are a few hundred KB of scripts that compress to about 40%.
    gzip on;
    gzip_proxied any;
    gzip_vary on;
    gzip_types text/css text/javascript application/javascript application/json image/svg+xml;

    location / {
        proxy_pass http://127.0.0.1:<port>;
        proxy_http_version 1.1;

        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        proxy_buffering off;
        proxy_request_buffering off;
        proxy_read_timeout 3600;
        proxy_send_timeout 3600;
    }
}
```

Enable the site:

```bash
sudo ln -s <app-root>/nginx/<domain>.conf /etc/nginx/sites-enabled/<domain>.conf
sudo nginx -t
sudo systemctl reload nginx
```

Ask Certbot to issue the certificate and update nginx:

```bash
sudo certbot --nginx -d <domain>
```

Choose HTTP-to-HTTPS redirect when prompted. Certbot will add the TLS listener,
certificate paths, and redirect handling. Confirm nginx still passes
`X-Forwarded-Proto`; memd uses it to mark session cookies secure behind the
reverse proxy.

Test:

```bash
curl -I http://<domain>
curl -I https://<domain>
```

Expected:

```
HTTP -> 301 redirect to HTTPS
HTTPS -> 200 OK from memd
```

## CI Deploys From GitHub

Once the manual setup above works, pushes to `main` can deploy themselves. The
repository ships the two halves:

- `.github/workflows/deploy.yml` — the GitHub Actions workflow. On every push to
  `main` (or a manual run) it opens one SSH connection to the host.
- `build/ci-deploy.sh` — what that connection runs. The deploy key is pinned in
  `authorized_keys` to this single forced command with `restrict`, so the key
  cannot open a shell, forward ports, or run anything else. It syncs
  `<app-root>/repo` to `origin/main`, builds, swaps the binary into
  `releases/current/`, then waits for the service to answer on the new binary.
  If it does not within 60 seconds the previous binary is restored and the run
  fails, so a green run means the service is serving.

The restart is handled by a systemd path unit (`memd-restart.path`) that
watches `releases/current/memd` and restarts `memd.service` whenever the file
changes, so the app user never needs `sudo`.

One-shot setup, as root on the host, after `git pull` in `<app-root>/repo`.
`build/ci-deploy.sh` must already be on `origin/main`: every deploy resets the
checkout to `main`, so a forced command pinned from an unmerged branch deletes
itself on the first run (`ci-setup.sh` warns about this).

```bash
sudo bash <app-root>/repo/build/ci-setup.sh --host <public-ip>
```

It reads the app user and root from the installed `memd.service`, installs the
path unit, generates an ed25519 deploy key and pins it, and prints the four
values to store as repository secrets (Settings -> Secrets and variables ->
Actions):

| Secret | Value |
|--------|-------|
| `DEPLOY_HOST` | the `--host` you passed (an IP keeps SSH independent of DNS or a CDN proxy) |
| `DEPLOY_USER` | `<app-user>` |
| `DEPLOY_SSH_KEY` | the private key, printed once and not kept on the host |
| `DEPLOY_KNOWN_HOSTS` | the host's ed25519 key line |

Pass `--pubkey <file>` instead to pin a key you generated elsewhere. Optionally
set the repository variable `DEPLOY_URL` to `https://<domain>`; the workflow
then verifies the public site after each deploy.

The forced command runs without a login profile, so `go` and `npm` must be
reachable at `/usr/local/go/bin`, `/usr/local/bin`, `/usr/bin`, or under the app
user's `~/go/bin` / `~/.local/bin`. `ci-setup.sh` warns when they are not.

Rollback after a bad CI deploy is automatic. For a manual one, `rollback.sh`
above still works and the path unit restarts the service for you.

## Future Deploys

Run the source update and deploy as the service user:

```bash
sudo -iu <app-user>
cd <app-root>/repo
git pull --ff-only
<app-root>/deploy.sh
exit
sudo systemctl restart memd
```

Rollback:

```bash
sudo -iu <app-user>
<app-root>/rollback.sh
exit
sudo systemctl restart memd
```

The rollback script consumes the previous release. Running it twice without a
new deploy fails intentionally.

## Backups

memd has a built-in encrypted backup. A super admin configures it in the admin
console (`/admin` → **Backup**): a private Git repository (HTTPS URL, Git
username, personal access token with write access to the repository's
contents) and a passphrase. From then on memd seals a snapshot of its own
database once a day at the configured UTC time, and on demand with **Back up
now**, and commits + pushes it to that repository. **Download backup** hands
you the same archive as a file without touching the repository.

What an archive holds (a tar.gz sealed with AES-256-GCM under an Argon2id key
derived from the passphrase):

- `memd.db` — a consistent `VACUUM INTO` snapshot of the account database:
  users, teams, directory and connector records, Git PATs, OIDC settings and
  the backup settings themselves. It is verified with `PRAGMA integrity_check`
  before it is packed.
- `manifest.json` — format/version, creation time, memd version, hostname.
- `env` — the `MEMD_SESSION_SECRET` and `MEMD_SESSION_MAX_AGE` lines from the
  process environment, when set, so sessions can survive a rebuild.

Layout of the backup repository:

```
README.md                          what the files are + the restore command
backups/LATEST                     name of the newest archive
backups/memd-20260916T030000Z.memdbk
backups/memd-20260915T030000Z.memdbk
...
```

Each run commits as `memd backup <name> (scheduled|manual)`. Archives older
than **Retention days** (default 30; 0 keeps all) are deleted from the
repository after each run, judged by the timestamp in the file name. The
working copy lives under `<config dir>/workdirs/_backup`.

The passphrase is the only key. An archive can only be opened with the
passphrase that was in force when it was made — memd keeps no history of old
passphrases, so changing it does not re-seal existing archives, and losing it
means those backups cannot be read by anyone. Store it outside memd (a password
manager), never in the backup repository. The token and passphrase are stored
in `memd.db` like the other control-plane secrets and are never returned by the
API; the admin page only shows whether they are set.

Restoring on a fresh host, with the service stopped:

```bash
git clone https://github.com/<you>/memd-backups.git
name="$(cat memd-backups/backups/LATEST)"
export MEMD_BACKUP_PASSPHRASE='<the passphrase>'   # or omit and be prompted
memd backup inspect --in "memd-backups/backups/$name"
memd backup restore --in "memd-backups/backups/$name" \
  --out <app-root>/runtime/data/memd.db            # add --force to overwrite
```

`restore` refuses to overwrite an existing database unless `--force` is given,
removes stale `-wal`/`-shm` files next to the destination, verifies the restored
file, and — if the archive carried environment lines — writes them beside it as
`env.restored`. That file is not applied automatically: merge the lines you want
(at least `MEMD_SESSION_SECRET`, if existing sessions should keep working) into `<app-root>/runtime/env`, recreate the rest of the
environment from the [Clone And Prepare](#clone-and-prepare) section, and start
the service. Git working copies under `workdirs/` are re-cloned from their
remotes on demand and are not part of the archive.

Local-folder memory directories are not included either; back those up
separately. Memory content should ideally live in user-owned Git repositories
configured in the UI (HTTPS remotes backed by repo-scoped PATs).

## Security Notes

- Keep memd bound to `127.0.0.1`; expose it through nginx over HTTPS.
- Set `MEMD_SESSION_SECRET` before serving real users.
- Prefer connector header auth: `Authorization: Bearer <token>`.
- Avoid token-in-URL connector forms for public deployments when the client can
  send headers.
- Use HTTPS Git remotes plus repo-scoped PATs for Git-backed directories. Treat
  those PATs as credentials and rotate them through your Git provider when
  needed.
- Do not give the service user `sudo` unless you need it.
- Keep the host patched and monitor nginx/systemd logs.
