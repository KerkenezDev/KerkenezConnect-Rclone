# Security Policy

## Supported Versions

Only the latest tagged release on the `main` branch receives security updates.

## Reporting a Vulnerability

Please report suspected security vulnerabilities privately via **GitHub Security Advisories** on the `KerkenezDev/KerkenezConnect-Rclone` repository (or, if advisories are unavailable, open an issue without disclosing exploit details or credentials so maintainers can coordinate privately).

Include:
- Affected release tag (`rclone-kc.exe version` or `POST /kc/info`).
- Minimal reproduction steps and impact summary.

## Security Posture & Hardening Invariants

- **Minimal compiled-in surface:** Only `local` and `sftp` backends (with `crypt` unregistered from `fs.Registry`) and `rcd`, `serve http`, `serve sftp`, and `version` commands.
- **Strict RC allowlist:** `rc.Calls` is replaced with a fixed allowlist with `NoAuth = false` on every call; `options/set`, `core/command`, `backend/command`, `sync/move`, `config/*`, `operations/purge`, and `operations/delete*` are unregistered.
- **Loopback + auth only RC:** `rcd` rejects non-loopback addresses, missing auth, `--rc-no-auth`, `--rc-serve`, positional `<files>`, and wildcard CORS.
- **No implicit SSH keys, auth proxy, or symlink escapes:** `authorized_keys` and `auth_proxy` are cleared and rejected; `:local` defaults `skip_links=true` and rejects `copy_links=true` / `links=true` (including `_config.Links` and CLI `-L`/`--links`); `:sftp` restricts connection parameters to a loopback allowlist (blocking `ssh=`, `key_file=`, `known_hosts_file=`, and `global.*`).
- **Continuous scanning:** Every CI run, release build, and a weekly scheduled audit (`.github/workflows/security-audit.yml`) run `govulncheck ./...` to fail on any reachable vulnerability. Weekly Dependabot PRs track `gomod` and `github-actions` updates.
