# Hosting memd

The short version: memd is one program and one data folder. To run it on a Linux
server with systemd, releases and rollback, follow [self-hosting.md](self-hosting.md).

## 1. Build it

You need Go and Node.

```bash
bash build/build.sh host
cp dist/*/memd-* memd
```

## 2. Give it a secret and a place for its data

```bash
mkdir -p ~/memd-data
export MEMD_SESSION_SECRET="$(openssl rand -base64 48)"   # save it, and use the same one every time
export MEMD_DATABASE_URL="sqlite://$HOME/memd-data/memd.db"
export XDG_CONFIG_HOME="$HOME/memd-data"
```

The memory files memd keeps itself are then in `~/memd-data/memd/local`. A Mac
ignores the last line and keeps them in `~/Library/Application Support/memd/local`.

## 3. Add two users

```bash
./memd user add admin --admin   # looks after memd, and has no memory of their own
./memd user add asha            # has memory and agents
```

Someone who signs in a new way, such as Google after a password, gets the account that already has
their verified email or phone number. For an account with a password, say what its email is with
`memd user email NAME EMAIL`.

The first command makes the database. Both ask for a password. `./memd user`
lists the other commands.

## 4. Start it

```bash
./memd serve
```

Open <http://127.0.0.1:7878> and sign in as `asha`. The first page makes a
memory, shows how to connect an agent, and tells you when the agent has saved
something.

## Opening it to others

- Put a web server with HTTPS in front, because memd listens only on this
  computer. The nginx part of [self-hosting.md](self-hosting.md#nginx-and-tls)
  can be copied. Claude.ai and ChatGPT need this; agents on your own computer
  don't.
- To sign in with your own identity provider, see
  [Authentication & SSO](../README.md#authentication--sso-oidc). Local users then
  sign in at `/auth/local`, and the admin at `/admin`.

## What to back up

The database, the session secret, and the memory files from step 2. memd's own
encrypted backup covers the database, not those files. Memory kept in a Git repo
is already in that repo.
