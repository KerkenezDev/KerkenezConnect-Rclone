# KerkenezConnect-Rclone

Slim-importer, security-hardened Windows engine (`rclone-kc.exe`) for **Kerkenez Connect LAN Share**, built from a pinned stable upstream release of MIT-licensed [`github.com/rclone/rclone`](https://github.com/rclone/rclone) (`v1.76.1`).

Instead of maintaining a 500k-line fork, this module blank-imports only the exact backends and commands Kerkenez Connect requires:

- **Backends (2 only):** `local`, `sftp`
- **Commands:** `rcd`, `serve` (`http`, `sftp`), `version`
- **Excluded:** 70+ cloud backends, dynamic plugins, mount drivers, `bisync`, `selfupdate`, `gui`, `config`, `purge`, `delete`, `move`, and all other `serve/*` protocols.

## Security Hardening

- **Strict RC Allowlist:** Replaces `rc.Calls` with a newly built registry containing only required endpoints, with `NoAuth = false` on every call. `options/set`, `core/command`, `backend/command`, `sync/move`, `config/*`, `operations/purge`, and `operations/delete*` are unregistered.
- **Loopback + Auth Only RC:** `rcd` refuses non-loopback binds, `--rc-no-auth`, missing credentials, `--rc-serve`, positional `<files>`, and wildcard CORS.
- **No Implicit SSH Keys or Auth Proxy:** `sftp.Opt.AuthorizedKeys` and `proxy.Opt.AuthProxy` are forced empty; `serve/start` rejects `auth_proxy`/`proxyOpt`, `no_auth`, `stdio`, `authorized_keys`, non-loopback `sftp` binds, and writable `serve/http` in both flat and nested forms.
- **Symlink & `:sftp` `os/exec` Protection:** `:local` defaults `skip_links=true` and rejects `copy_links=true`, `links=true`, and `global.*`. `:sftp` strictly allowlists loopback connection parameters and rejects `ssh`, `key_file`, `known_hosts_file`, and command overrides.
- **Config & Env Isolation:** Scrubs ambient `RCLONE_CONFIG*` and security-sensitive `RCLONE_*` environment variables at startup.
- **Offline Embedded Template:** Replaces `lib/http.Assets` with a zero-external-URL Kerkenez HTML template (`templates/index.html`) for read-only Open LAN Web Serve.

See [docs/engine-contract.md](docs/engine-contract.md) for the full RC API contract.

## Development & Tests

```powershell
# Run surface-lock, hardening, and loopback integration tests
go test -v ./...

# Check for reachable vulnerabilities
govulncheck ./...

# Build stripped static Windows x64 binary (target < 30 MB)
$env:CGO_ENABLED="0"; $env:GOOS="windows"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w -X main.kcVersion=v0.1.0" -o dist/rclone-kc.exe .
```

Releases are built and published automatically by GitHub Actions (`.github/workflows/release.yml`) on semver tags (`v*`).

## Security & Legal

- **Security policy:** See [SECURITY.md](SECURITY.md) for reporting vulnerabilities and hardening invariants.
- **License & attribution:** MIT License — see [LICENSE](LICENSE) and [NOTICE](NOTICE). Built on upstream MIT-licensed rclone (Copyright (C) 2012 Nick Craig-Wood and rclone contributors).
- **Non-affiliation:** KerkenezConnect-Rclone is an independent slim-importer distribution for Kerkenez Connect and is not affiliated with, endorsed by, or sponsored by the rclone project or its maintainers.
