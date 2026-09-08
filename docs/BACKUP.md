# Backup & Restore

Everything lives in one SQLite file: service history, groups, webhook config, active
monitors, accounts, settings. Backing up the dashboard means backing up that file.

## Creating a backup

**From the UI:** open **Settings → Backup → Download Backup**. This downloads
a `lantern-backup-<timestamp>.db` file.

**From the API:**

```bash
curl -o lantern-backup.db http://localhost:7654/api/backup \
  -H "Authorization: Bearer your_token_here"
```

`GET /api/backup` has required authentication since v0.60.0. Pass a bearer token as above,
or a session cookie if you're scripting against a signed-in session.

Both paths run SQLite's `VACUUM INTO`, which writes one consistent snapshot even while
Lantern is running and taking writes. No need to stop the container, and no chance of
grabbing a half-written WAL mid-checkpoint.

## Restoring a backup

Restoring means putting the backup where the live database is, so it needs a brief
restart:

```bash
# 1. Stop Lantern
docker compose down

# 2. Copy the backup over the live database.
#    The default path inside the named volume is /data/lantern.db. Find the
#    volume's real path on the host with:
docker volume inspect lantern_lantern_data --format '{{.Mountpoint}}'

#    Then, as root (Docker volumes are typically root-owned):
sudo cp lantern-backup.db /var/lib/docker/volumes/lantern_lantern_data/_data/lantern.db

# 3. Remove any leftover WAL/SHM files from the previous run so SQLite
#    doesn't try to replay a WAL that no longer matches the restored file.
sudo rm -f /var/lib/docker/volumes/lantern_lantern_data/_data/lantern.db-wal \
           /var/lib/docker/volumes/lantern_lantern_data/_data/lantern.db-shm

# 4. Start Lantern back up
docker compose up -d
```

Outside Docker, with a bare `LANTERN_DB_PATH`, it's the same idea: stop the process,
overwrite the file at `LANTERN_DB_PATH`, remove any `-wal`/`-shm` siblings, start it
again.

## What's included

Everything stored in the database:

- status history, subject to `LANTERN_RETENTION_DAYS`
- diagnostic runs
- service groups
- maintenance state and maintenance windows
- saved webhook URLs and the webhook delivery history
- active monitor configurations, including captured TLS certificate expiry dates
- every account (username, bcrypt password hash, role) and any per-service API tokens

## What's not included

Anything outside the SQLite file. Your environment (`LANTERN_AUTH_TOKEN`,
`LANTERN_AUTH_USER`/`PASS`, the `LANTERN_WEBHOOK_*` variables) and your
`docker-compose.yml` or `.env`. Back those up separately if they hold anything you'd have
to reconstruct.

## Treat the snapshot as a secret

The file is a complete copy of the database. It holds the bcrypt hash of every account
password, the SHA-256 hashes of every live session token, your per-service API tokens, and
any webhook URLs saved through the UI. A Discord or Telegram webhook URL is itself a
credential.

Store backups the way you'd store the credentials inside them. Not in a public repo, not
in a world-readable directory, not in an object bucket you haven't locked down. Before
v0.60.0 this endpoint was reachable without a credential when only `LANTERN_AUTH_TOKEN`
was set. It's authenticated now, but any snapshot you took back then is still as sensitive
as its contents.
