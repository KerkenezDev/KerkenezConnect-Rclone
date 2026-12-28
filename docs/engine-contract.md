# KerkenezConnect-Rclone Engine Contract

This document defines the exact CLI startup contract, RC JSON API endpoints, hardening guarantees, and edge-case behaviors between `KerkenezConnect` (`--daemon`) and `rclone-kc.exe`.

All RC endpoints are served strictly on loopback with mandatory HTTP Basic Auth and are restricted to a fixed allowlist (`NoAuth = false` on every call).

---

## 1. Engine Boot & Ephemeral Port Discovery

```text
rclone-kc.exe rcd \
  --rc-addr=127.0.0.1:0 \
  --rc-user=<random> \
  --rc-pass=<random> \
  --config=<isolated-empty-rclone.conf> \
  --cache-dir=<isolated-cache-dir> \
  --use-json-log
```

### Ephemeral Port Discovery (`--use-json-log`)
When `--rc-addr=127.0.0.1:0` is passed, rclone prints a structured JSON log line (to stderr) containing:

```json
{"level":"notice","msg":"Serving remote control on http://127.0.0.1:54321/","source":"rcserver/rcserver.go:144","time":"..."}
```

`KerkenezConnect` parses the `msg` field matching the prefix `"Serving remote control on "` and extracts the bound URI/port (avoiding TOCTOU port-preselection races).

### Boot Restrictions
The hardened `rcd` wrapper rejects startup if any of the following are present:
- Positional `<files>` argument or `--rc-files`
- `--rc-serve`
- `--rc-no-auth`
- Missing authentication (`--rc-user` + `--rc-pass` or `--rc-htpasswd`)
- Wildcard `--rc-allow-origin "*"`
- Non-loopback `--rc-addr` (`0.0.0.0`, `::`, bare `:port`, LAN IPs, `unix://`, or absolute file paths)

Non-`rcd` commands reject `--rc`, `--rc-no-auth`, `--rc-serve`, and `--rc-files`. Ambient environment variables such as `RCLONE_CONFIG`, `RCLONE_CONFIG_*`, `RCLONE_CACHE_DIR`, `RCLONE_AUTH_PROXY`, `RCLONE_SFTP_*`, `RCLONE_LOCAL_COPY_LINKS`, `RCLONE_LOCAL_LINKS`, `RCLONE_RC_*` (security-sensitive), `RCLONE_PASSWORD_COMMAND`, and `RCLONE_METADATA_MAPPER` are scrubbed at startup.

---

## 2. Engine Metadata & Secret Obscuring

### `POST /kc/info`
Returns engine build metadata for installer/diagnostics checks:
```json
{
  "kcVersion": "v0.1.0",
  "upstreamRcloneVersion": "v1.76.1",
  "goVersion": "go1.26.x"
}
```
> `upstreamRcloneVersion` (and `fs.Version`) is normalized to strip any `-DEV` suffix from upstream release builds.

### `POST /core/obscure`
Uses upstream rclone's built-in `core/obscure` endpoint (`fs/rc/internal.go`):
- Request: `{"clear": "<ephemeralPass>"}`
- Response: `{"obscured": "<rclone-obscured>"}`

Used by `KerkenezConnect` to build in-memory `:sftp,...:` connection strings without writing credentials to `rclone.conf` or duplicating obscure crypto in C#.

---

## 3. KC-to-KC SFTP Serving (`serve/start`, `type: "sftp"`)

### Request
```json
{
  "type": "sftp",
  "fs": ":local,skip_links=true:C:/Shared/Folder",
  "addr": "127.0.0.1:0",
  "user": "<ephemeral-user>",
  "pass": "<ephemeral-pass>",
  "vfsOpt": { "ReadOnly": true }
}
```

### Response
```json
{
  "id": "sftp-1234abcd",
  "addr": "127.0.0.1:54322"
}
```

### Hardening Guarantees
- `addr` must be explicitly loopback (`127.0.0.1`, `::1`, or `localhost`).
- `user` and `pass` must be non-empty.
- `proxyOpt` / `auth_proxy`, `no_auth`, `stdio`, and `authorized_keys` are rejected in both flat snake_case and nested `opt` forms.
- `fs` must be `:local` (or bare path) without `copy_links=true`, `links=true`, or `global.*`.

### Host Key & `known_hosts_file` Rationale
When `key` is omitted on `serve/start` (`type="sftp"`), `cmd/serve/sftp` auto-generates RSA, ECDSA, and Ed25519 host keys once and caches them under `<cache-dir>/serve-sftp` (isolated inside `%AppData%\Kerkenez\connect\rclone\cache`). On the client side, `backend/sftp` leaves `known_hosts_file` empty. This is safe because `serve/sftp` binds strictly to `127.0.0.1` and every byte between peers travels inside Kerkenez Connect's mutual-TLS (`krcl/1`) tunnel verified against the isolated DPAPI peer trust store.

### Lifecycle Endpoints
- `POST /serve/list` → `{"list": [...]}`
- `POST /serve/stop` with `{"id": "<serverId>"}`
- `POST /serve/stopall`
- `POST /serve/types` → `{"types": ["http", "sftp"]}`

---

## 4. Open LAN Web Serve (`serve/start`, `type: "http"`)

### Request
```json
{
  "type": "http",
  "fs": ":local,skip_links=true:C:/Shared/Folder",
  "addr": "192.168.1.10:1771",
  "baseurl": "/s/<128-bit-random-token>",
  "user": "share",
  "pass": "<optional-pin>",
  "disable_zip": true,
  "vfsOpt": { "ReadOnly": true }
}
```

### Hardening & Behavior
- `vfsOpt.ReadOnly` is **always forced `true`**; explicit `read_only=false` or `vfsOpt.ReadOnly=false` is rejected.
- `proxyOpt` / `auth_proxy`, `no_auth`, `stdio`, `authorized_keys`, and `unix://` / file-path listeners are rejected.
- Requests outside `/s/<token>/` return HTTP `404`.
- Directory listings render the embedded offline Kerkenez template (`templates/index.html`) assigned via `libhttp.Assets = kcAssets`, containing zero external URLs.
- Write verbs (`PUT`, `DELETE`, `POST`) are rejected with HTTP `405 Method Not Allowed`.
- `disable_zip: true` disables on-demand `?download=zip` streaming (recommended safeguard for large folders).

---

## 5. Client Operations (Ephemeral `:sftp` Connection Strings)

Only allowlisted `:sftp` parameters are accepted (`host` must be loopback `127.0.0.1` / `::1` / `localhost`, `port`, `user`, `pass`, `disable_hashcheck`, `chunk_size`, `concurrency`, `idle_timeout`, `skip_links`). Any `os/exec` vector or override such as `ssh`, `key_file`, `known_hosts_file`, `md5sum_command`, `sha1sum_command`, `shell_type`, or `global.*` is rejected.

### Browse & Stat
- `POST /operations/list`
  ```json
  {
    "fs": ":sftp,host=127.0.0.1,port=54322,user=<u>,pass=<obscured>:",
    "remote": "",
    "opt": { "recurse": false, "noMimeType": true }
  }
  ```
- `POST /operations/stat`
  ```json
  {
    "fs": ":sftp,host=127.0.0.1,port=54322,user=<u>,pass=<obscured>:",
    "remote": "file.txt"
  }
  ```

### Copy (`POST /sync/copy`)
```json
{
  "srcFs": ":sftp,host=127.0.0.1,port=54322,user=<u>,pass=<obscured>:",
  "dstFs": ":local,skip_links=true:C:/Downloads/Share",
  "_async": true,
  "_config": { "Transfers": 4, "MultiThreadStreams": 4, "CheckSum": false },
  "_filter": { "ExcludeRule": ["node_modules/**", ".git/**"] }
}
```

### Dry-Run Safe Mirror Sync (`POST /sync/sync`)
Step 1 — Dry-run preview (mandatory before live sync):
```json
{
  "srcFs": ":sftp,host=127.0.0.1,port=54322,user=<u>,pass=<obscured>:",
  "dstFs": ":local,skip_links=true:C:/Mirror/Dest",
  "combined": true,
  "missingOnSrc": true,
  "missingOnDst": true,
  "differ": true,
  "_config": { "DryRun": true }
}
```
Response includes `combined`, `missingOnSrc`, `missingOnDst`, and `differ` arrays.

Step 2 — Live sync with optional Safe Trash:
```json
{
  "srcFs": ":sftp,host=127.0.0.1,port=54322,user=<u>,pass=<obscured>:",
  "dstFs": ":local,skip_links=true:C:/Mirror/Dest",
  "_config": {
    "BackupDir": ":local,skip_links=true:C:/Users/<user>/AppData/Roaming/Kerkenez/connect/rclone/backups/<jobId>/<timestamp>"
  }
}
```
> **Important:** `BackupDir` must be passed inside `_config` (there is no top-level `backupDir` parameter in `sync/sync`) and MUST point to a **non-overlapping** directory outside `<dest>` on the same `:local` remote. Passing `<dest>/.kc-backup/` fails fatally due to rclone's `OverlappingFilterCheck`.

### Integrity Verification (`POST /operations/check`)
```json
{
  "srcFs": ":sftp,host=127.0.0.1,port=54322,user=<u>,pass=<obscured>:",
  "dstFs": ":local,skip_links=true:C:/Mirror/Dest"
}
```

---

## 6. Live Telemetry, Throttling & Shutdown

- `POST /core/stats` — per-file progress, bytes, speed, ETA, percentage (optional `group` filter).
- `POST /core/bwlimit` — `{"rate": "50M"}` or `{"rate": "off"}` to adjust bandwidth live.
- `POST /job/status` — `{"jobid": 1}`
- `POST /job/stop` — `{"jobid": 1}`
- `POST /job/list` — list active/finished job IDs
- `POST /core/quit` — graceful shutdown of `rclone-kc.exe`.

---

## 7. Allowlisted RC Endpoints

```text
config/providers
core/bwlimit, core/group-list, core/obscure, core/pid, core/quit,
core/stats, core/stats-delete, core/stats-reset, core/transferred, core/version
job/list, job/status, job/stop, job/stopgroup
kc/info
operations/about, operations/check, operations/copyfile, operations/fsinfo,
operations/list, operations/size, operations/stat
rc/list, rc/noopauth
serve/list, serve/start, serve/stop, serve/stopall, serve/types
sync/copy, sync/sync
```

- All other endpoints (including `options/set`, `core/command`, `backend/command`, `sync/move`, `config/setpath`, `config/create`, `config/update`, `config/delete`, `operations/purge`, `operations/delete*`, `rc/panic`, and `rc/fatal`) are unregistered and return `404`.
- `fs.Registry` is restricted to `local` and `sftp` only at startup (upstream `fs/operations/lsjson.go` transitively imports `backend/crypt`, so `crypt` is explicitly unregistered and cannot be selected via `config/providers` or `fs` strings).
