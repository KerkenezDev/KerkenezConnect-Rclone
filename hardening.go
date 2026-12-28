package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"github.com/rclone/rclone/cmd"
	cmdserve "github.com/rclone/rclone/cmd/serve"
	"github.com/rclone/rclone/cmd/serve/proxy"
	servesftp "github.com/rclone/rclone/cmd/serve/sftp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fs/rc"
	libhttp "github.com/rclone/rclone/lib/http"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/spf13/cobra"
)

//go:embed templates/index.html
var kcAssets embed.FS

var hardeningOnce sync.Once

// allowedRcEndpoints is the strict RC allowlist. Everything else (including
// options/set, core/command, backend/command, sync/move, config/*,
// operations/delete*, operations/purge, rc/panic, rc/fatal) is excluded.
var allowedRcEndpoints = map[string]bool{
	"core/version":      true,
	"core/obscure":      true,
	"core/stats":        true,
	"core/transferred":  true,
	"core/stats-reset":  true,
	"core/stats-delete": true,
	"core/group-list":   true,
	"core/bwlimit":      true,
	"core/quit":         true,
	"core/pid":          true,

	"job/status":    true,
	"job/stop":      true,
	"job/list":      true,
	"job/stopgroup": true,

	"serve/start":   true,
	"serve/stop":    true,
	"serve/list":    true,
	"serve/stopall": true,
	"serve/types":   true,

	"operations/list":     true,
	"operations/stat":     true,
	"operations/check":    true,
	"operations/copyfile": true,
	"operations/size":     true,
	"operations/fsinfo":   true,
	"operations/about":    true,

	"sync/copy": true,
	"sync/sync": true,

	"config/providers": true,
	"rc/list":          true,
	"rc/noopauth":      true,
}

// fsValidatingEndpoints lists RC endpoints whose fs / srcFs / dstFs /
// checkFileFs parameters must pass strict connection-string validation.
var fsValidatingEndpoints = map[string][]string{
	"operations/list":     {"fs"},
	"operations/stat":     {"fs"},
	"operations/size":     {"fs"},
	"operations/fsinfo":   {"fs"},
	"operations/about":    {"fs"},
	"operations/copyfile": {"srcFs", "dstFs"},
	"operations/check":    {"srcFs", "dstFs", "checkFileFs"},
	"sync/copy":           {"srcFs", "dstFs"},
	"sync/sync":           {"srcFs", "dstFs"},
}

// allowedSftpParams restricts inline :sftp,...: connection strings to safe
// loopback parameters so os/exec vectors like ssh= or external key/command
// overrides can never be invoked.
var allowedSftpParams = map[string]bool{
	"host":              true,
	"port":              true,
	"user":              true,
	"pass":              true,
	"disable_hashcheck": true,
	"chunk_size":        true,
	"concurrency":       true,
	"idle_timeout":      true,
	"skip_links":        true,
}

// applyHardening configures compile-time/startup security defaults, scrubs
// ambient environment overrides, wraps rcd/serve commands, and swaps rc.Calls
// with a strict allowlisted registry. Safe to call multiple times (idempotent).
func applyHardening() {
	hardeningOnce.Do(func() {
		// 0. Normalize upstream fs.Version (strip -DEV suffix using build info).
		normalizeUpstreamVersion()

		// 1. Replace default HTTP directory template with embedded Kerkenez template.
		libhttp.Assets = kcAssets

		// 2. Scrub ambient env vars so global rclone configs or overrides cannot leak in.
		scrubAmbientEnv()

		// 3. Clear dangerous upstream defaults.
		servesftp.Opt.AuthorizedKeys = ""
		proxy.Opt.AuthProxy = ""

		// 4. Restrict registered backends to local and sftp only (fs/operations/lsjson.go
		//    transitively imports backend/crypt, so unregister it from fs.Registry),
		//    and default local backend skip_links to true (copy_links & links stay false).
		restrictRegisteredBackends()
		setLocalBackendDefaults()

		// 5. Wrap rcd, serve, and version CLI commands with startup validation/info.
		wrapRcdCommand()
		wrapServeCommands()
		wrapVersionCommand()

		// 6. Replace rc.Calls with a strict allowlisted registry (NoAuth forced false).
		rc.Calls = buildHardenedRegistry(rc.Calls)
	})
}

func scrubAmbientEnv() {
	exact := map[string]bool{
		"RCLONE_CONFIG":           true,
		"RCLONE_CACHE_DIR":        true,
		"RCLONE_AUTH_PROXY":       true,
		"RCLONE_LOCAL_COPY_LINKS": true,
		"RCLONE_LOCAL_LINKS":      true,
		"RCLONE_COPY_LINKS":       true,
		"RCLONE_LINKS":            true,
		"RCLONE_RC_NO_AUTH":       true,
		"RCLONE_RC_SERVE":         true,
		"RCLONE_RC_FILES":         true,
		"RCLONE_RC_ALLOW_ORIGIN":  true,
		"RCLONE_RC_ALLOW_HOST":    true,
		"RCLONE_PASSWORD_COMMAND": true,
		"RCLONE_METADATA_MAPPER":  true,
	}
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if exact[upper] ||
			strings.HasPrefix(upper, "RCLONE_CONFIG_") ||
			strings.HasPrefix(upper, "RCLONE_SFTP_") {
			_ = os.Unsetenv(key)
		}
	}
}

func normalizeUpstreamVersion() {
	if !strings.HasSuffix(fs.Version, "-DEV") {
		return
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range bi.Deps {
			if dep.Path == "github.com/rclone/rclone" && dep.Version != "" {
				fs.Version = dep.Version
				return
			}
		}
	}
	fs.Version = strings.TrimSuffix(fs.Version, "-DEV")
}

func wrapVersionCommand() {
	verCmd := findSubcommand(cmd.Root, "version")
	if verCmd == nil {
		return
	}
	if verCmd.RunE != nil {
		origRunE := verCmd.RunE
		verCmd.RunE = func(c *cobra.Command, args []string) error {
			err := origRunE(c, args)
			if err == nil {
				fmt.Printf("- kc/version: %s\n", kcVersion)
			}
			return err
		}
		return
	}
	origRun := verCmd.Run
	verCmd.Run = func(c *cobra.Command, args []string) {
		if origRun != nil {
			origRun(c, args)
		}
		fmt.Printf("- kc/version: %s\n", kcVersion)
	}
}

func restrictRegisteredBackends() {
	filtered := fs.Registry[:0]
	for _, info := range fs.Registry {
		if info.Name == "local" || info.Name == "sftp" {
			filtered = append(filtered, info)
		}
	}
	fs.Registry = filtered
}

func setLocalBackendDefaults() {
	info, err := fs.Find("local")
	if err != nil || info == nil {
		return
	}
	for i := range info.Options {
		switch info.Options[i].Name {
		case "skip_links":
			info.Options[i].Default = true
		case "copy_links", "links":
			info.Options[i].Default = false
		}
	}
}

// validateCLIArgs unconditionally rejects dangerous RC/symlink/exec CLI flags
// across all commands (including rcd) so cobra.OnInitialize(initConfig) cannot
// launch an unguarded RC server or apply forbidden flags before Run executes.
func validateCLIArgs(args []string) error {
	forbiddenFlags := map[string]bool{
		"--rc":               true,
		"--rc-no-auth":       true,
		"--rc-serve":         true,
		"--rc-files":         true,
		"--rc-web-gui":       true,
		"--copy-links":       true,
		"--local-copy-links": true,
		"--links":            true,
		"--local-links":      true,
		"--password-command": true,
		"--metadata-mapper":  true,
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "-L" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 && strings.ContainsRune(a[1:], 'L')) {
			return fmt.Errorf("flag %q is forbidden", a)
		}
		flagName := a
		if idx := strings.IndexByte(a, '='); idx >= 0 {
			flagName = a[:idx]
		}
		if forbiddenFlags[flagName] {
			return fmt.Errorf("flag %q is forbidden", flagName)
		}
	}
	return nil
}

func wrapRcdCommand() {
	rcdCmd := findSubcommand(cmd.Root, "rcd")
	if rcdCmd == nil {
		return
	}
	origRun := rcdCmd.Run
	rcdCmd.Run = func(c *cobra.Command, args []string) {
		if err := validateRcdStartup(&rc.Opt, args); err != nil {
			fs.Fatalf(nil, "rcd refused to start: %v", err)
		}
		if origRun != nil {
			origRun(c, args)
		}
	}
}

func wrapServeCommands() {
	if sftpCmd := findSubcommand(cmdserve.Command, "sftp"); sftpCmd != nil {
		origRun := sftpCmd.Run
		sftpCmd.Run = func(c *cobra.Command, args []string) {
			if proxy.Opt.AuthProxy != "" {
				fs.Fatalf(nil, "serve sftp refused: --auth-proxy is disabled")
			}
			if servesftp.Opt.AuthorizedKeys != "" {
				fs.Fatalf(nil, "serve sftp refused: --authorized-keys is disabled")
			}
			if servesftp.Opt.NoAuth {
				fs.Fatalf(nil, "serve sftp refused: --no-auth is disabled")
			}
			if servesftp.Opt.Stdio {
				fs.Fatalf(nil, "serve sftp refused: --stdio is disabled")
			}
			if err := validateLoopbackAddr(servesftp.Opt.ListenAddr, false); err != nil {
				fs.Fatalf(nil, "serve sftp refused: %v", err)
			}
			if servesftp.Opt.User == "" || servesftp.Opt.Pass == "" {
				fs.Fatalf(nil, "serve sftp refused: explicit --user and --pass are required")
			}
			if len(args) > 0 {
				if err := validateFsString(args[0], false); err != nil {
					fs.Fatalf(nil, "serve sftp refused: %v", err)
				}
			}
			if origRun != nil {
				origRun(c, args)
			}
		}
	}

	if httpCmd := findSubcommand(cmdserve.Command, "http"); httpCmd != nil {
		origRun := httpCmd.Run
		httpCmd.Run = func(c *cobra.Command, args []string) {
			if proxy.Opt.AuthProxy != "" {
				fs.Fatalf(nil, "serve http refused: --auth-proxy is disabled")
			}
			vfscommon.Opt.ReadOnly = true
			if len(args) > 0 {
				if err := validateFsString(args[0], false); err != nil {
					fs.Fatalf(nil, "serve http refused: %v", err)
				}
			}
			if origRun != nil {
				origRun(c, args)
			}
		}
	}
}

func findSubcommand(parent *cobra.Command, name string) *cobra.Command {
	for _, sub := range parent.Commands() {
		if sub.Name() == name {
			return sub
		}
	}
	return nil
}

// validateRcdStartup enforces loopback-only, authenticated, non-serving RC startup.
func validateRcdStartup(opt *rc.Options, args []string) error {
	if opt == nil {
		return errors.New("rc options are nil")
	}
	if len(args) > 0 || opt.Files != "" {
		return errors.New("serving static files via rcd positional arg or --rc-files is disabled")
	}
	if opt.Serve {
		return errors.New("--rc-serve is disabled")
	}
	if opt.NoAuth {
		return errors.New("--rc-no-auth is disabled; authentication is mandatory")
	}
	hasBasic := opt.Auth.BasicUser != "" && opt.Auth.BasicPass != ""
	hasHtPasswd := opt.Auth.HtPasswd != ""
	if !hasBasic && !hasHtPasswd {
		return errors.New("authentication is required (--rc-user + --rc-pass or --rc-htpasswd)")
	}
	if strings.TrimSpace(opt.HTTP.AllowOrigin) == "*" {
		return errors.New("wildcard --rc-allow-origin \"*\" is disabled")
	}
	if len(opt.HTTP.ListenAddr) == 0 {
		return errors.New("at least one loopback --rc-addr is required")
	}
	for _, addr := range opt.HTTP.ListenAddr {
		if err := validateLoopbackAddr(addr, true); err != nil {
			return fmt.Errorf("invalid --rc-addr %q: %w", addr, err)
		}
	}
	return nil
}

// buildHardenedRegistry creates a fresh rc.Registry containing only allowlisted
// endpoints, wrapped security handlers, and kc/info. NoAuth is forced false.
func buildHardenedRegistry(orig *rc.Registry) *rc.Registry {
	reg := rc.NewRegistry()
	for _, call := range orig.List() {
		if !allowedRcEndpoints[call.Path] {
			continue
		}
		cloned := *call
		cloned.NoAuth = false
		if cloned.Path == "serve/start" {
			cloned.Fn = wrapServeStart(call.Fn)
		} else if keys, ok := fsValidatingEndpoints[cloned.Path]; ok {
			cloned.Fn = wrapFsCall(call.Fn, keys)
		}
		reg.Add(cloned)
	}

	reg.Add(rc.Call{
		Path:   "kc/info",
		NoAuth: false,
		Title:  "Return KerkenezConnect-Rclone engine metadata",
		Help:   "Returns kcVersion, upstreamRcloneVersion, and goVersion.",
		Fn: func(_ context.Context, _ rc.Params) (rc.Params, error) {
			return rc.Params{
				"kcVersion":             kcVersion,
				"upstreamRcloneVersion": fs.Version,
				"goVersion":             runtime.Version(),
			}, nil
		},
	})
	return reg
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return ip.IsLoopback()
}

// validateLoopbackAddr validates that addr is a loopback TCP host:port.
// When allowScheme is true, optional http:// or tls:// prefixes are stripped.
func validateLoopbackAddr(addr string, allowScheme bool) error {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return errors.New("address is empty")
	}
	lower := strings.ToLower(addr)
	if strings.HasPrefix(lower, "unix://") || filepath.IsAbs(addr) {
		return errors.New("unix sockets and file-path listeners are disabled")
	}
	if allowScheme {
		if strings.HasPrefix(lower, "http://") {
			addr = addr[len("http://"):]
		} else if strings.HasPrefix(lower, "tls://") {
			addr = addr[len("tls://"):]
		} else if strings.Contains(addr, "://") {
			return fmt.Errorf("unsupported listener scheme in %q", addr)
		}
	} else if strings.Contains(addr, "://") {
		return fmt.Errorf("listener scheme not allowed in %q", addr)
	}

	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("address must be host:port: %w", err)
	}
	if host == "" {
		return errors.New("wildcard bind (empty host) is disabled; use 127.0.0.1:<port> or [::1]:<port>")
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("host %q is not loopback (allowed: 127.0.0.1, ::1, localhost)", host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("invalid port %q", portStr)
	}
	return nil
}

func isFalseString(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

func isTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return !isFalseString(x)
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	default:
		return true
	}
}

func isExplicitFalse(v any) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case string:
		return isFalseString(x)
	case float64:
		return x == 0
	case int:
		return x == 0
	case int64:
		return x == 0
	default:
		return false
	}
}

func asNonEmptyString(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	s = strings.TrimSpace(s)
	return s, s != ""
}

// validateFsString checks that an rclone fs / srcFs / dstFs / BackupDir string
// targets only local or (when allowSftp is true) hardened loopback :sftp.
func validateFsString(raw string, allowSftp bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("fs path cannot be empty")
	}

	parsed, err := fspath.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid fs path %q: %w", raw, err)
	}

	for k := range parsed.Config {
		if strings.HasPrefix(strings.ToLower(k), "global.") {
			return fmt.Errorf("global.* option %q is forbidden in fs connection strings", k)
		}
	}

	switch parsed.Name {
	case "", ":local":
		for k, v := range parsed.Config {
			switch strings.ToLower(k) {
			case "copy_links":
				if !isFalseString(v) {
					return errors.New("copy_links=true is forbidden")
				}
			case "links":
				if !isFalseString(v) {
					return errors.New("links=true is forbidden")
				}
			}
		}
		return nil

	case ":sftp":
		if !allowSftp {
			return errors.New(":sftp backend is not allowed for this operation")
		}
		host := ""
		for k, v := range parsed.Config {
			lk := strings.ToLower(k)
			if !allowedSftpParams[lk] {
				return fmt.Errorf("disallowed :sftp parameter %q", k)
			}
			if lk == "host" {
				host = strings.TrimSpace(v)
			}
		}
		if host == "" {
			return errors.New(":sftp connection string requires loopback host")
		}
		if !isLoopbackHost(host) {
			return fmt.Errorf(":sftp host %q is not loopback (allowed: 127.0.0.1, ::1, localhost)", host)
		}
		return nil

	default:
		return fmt.Errorf("unsupported backend or config remote %q (only local and loopback :sftp are allowed)", parsed.Name)
	}
}

func validateConfigContextAndRaw(ctx context.Context, in rc.Params, allowSftp bool) error {
	// 1. Check already-parsed context ConfigInfo (jobs.NewJob runs rc.AddConfig
	//    before invoking call.Fn, capturing both nested _config and flat params).
	if ctx != nil {
		ci := fs.GetConfig(ctx)
		if len(ci.PasswordCommand) > 0 {
			return errors.New("PasswordCommand is forbidden")
		}
		if len(ci.MetadataMapper) > 0 {
			return errors.New("MetadataMapper is forbidden")
		}
		if ci.Links {
			return errors.New("Links is forbidden")
		}
		if ci.BackupDir != "" {
			if err := validateFsString(ci.BackupDir, allowSftp); err != nil {
				return fmt.Errorf("invalid BackupDir: %w", err)
			}
		}
	}

	// 2. Also inspect raw _config map/JSON string in case a handler is invoked
	//    directly in tests without going through jobs.NewJob.
	if rawCfg, ok := in["_config"]; ok && rawCfg != nil {
		cfgMap, err := toStringMap(rawCfg)
		if err != nil {
			return fmt.Errorf("invalid _config block: %w", err)
		}
		for k, v := range cfgMap {
			switch strings.ToLower(k) {
			case "passwordcommand", "password_command":
				if hasNonEmptyValue(v) {
					return errors.New("_config.PasswordCommand is forbidden")
				}
			case "metadatamapper", "metadata_mapper":
				if hasNonEmptyValue(v) {
					return errors.New("_config.MetadataMapper is forbidden")
				}
			case "configpath", "config_path":
				if hasNonEmptyValue(v) {
					return errors.New("_config.ConfigPath is forbidden")
				}
			case "copylinks", "copy_links":
				if isTruthy(v) {
					return errors.New("_config.CopyLinks is forbidden")
				}
			case "links":
				if isTruthy(v) {
					return errors.New("_config.Links is forbidden")
				}
			case "backupdir", "backup_dir":
				if s, ok := asNonEmptyString(v); ok {
					if err := validateFsString(s, allowSftp); err != nil {
						return fmt.Errorf("invalid _config.BackupDir: %w", err)
					}
				}
			}
		}
	}

	return nil
}

func hasNonEmptyValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(x) != ""
	case []string:
		return len(x) > 0
	case []any:
		return len(x) > 0
	default:
		return true
	}
}

func toStringMap(v any) (map[string]any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case rc.Params:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = val
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = val
		}
		return out, nil
	case string:
		if strings.TrimSpace(x) == "" {
			return nil, nil
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(x), &out); err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected object or JSON string, got %T", v)
	}
}

// lookupSingleCaseInsensitive scans the entire map and returns an error if more
// than one key matches any alias in names, eliminating random-map-order bypasses.
func lookupSingleCaseInsensitive(m map[string]any, names ...string) (any, bool, error) {
	var (
		matchedKey string
		matchedVal any
		found      bool
	)
	for k, v := range m {
		for _, n := range names {
			if strings.EqualFold(k, n) {
				if found {
					return nil, false, fmt.Errorf("ambiguous duplicate parameter %q and %q", matchedKey, k)
				}
				matchedKey = k
				matchedVal = v
				found = true
				break
			}
		}
	}
	return matchedVal, found, nil
}

func wrapFsCall(orig rc.Func, fsKeys []string) rc.Func {
	return func(ctx context.Context, in rc.Params) (rc.Params, error) {
		if err := validateConfigContextAndRaw(ctx, in, true); err != nil {
			return nil, err
		}
		for _, key := range fsKeys {
			raw, exists := in[key]
			if !exists || raw == nil {
				continue
			}
			s, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("parameter %q must be a string", key)
			}
			if key == "checkFileFs" && strings.TrimSpace(s) == "" {
				continue
			}
			if err := validateFsString(s, true); err != nil {
				return nil, fmt.Errorf("invalid %s: %w", key, err)
			}
		}
		return orig(ctx, in)
	}
}

func wrapServeStart(orig rc.Func) rc.Func {
	return func(ctx context.Context, in rc.Params) (rc.Params, error) {
		serveType, err := in.GetString("type")
		if err != nil {
			return nil, err
		}
		if serveType != "sftp" && serveType != "http" {
			return nil, fmt.Errorf("unsupported serve type %q (only \"sftp\" and \"http\" are allowed)", serveType)
		}

		fsStr, err := in.GetString("fs")
		if err != nil {
			return nil, err
		}
		if err := validateFsString(fsStr, false); err != nil {
			return nil, fmt.Errorf("serve/start rejected fs: %w", err)
		}
		if err := validateConfigContextAndRaw(ctx, in, false); err != nil {
			return nil, fmt.Errorf("serve/start rejected config: %w", err)
		}

		// Reject proxyOpt / auth_proxy in both nested and flat forms.
		if v, exists, err := lookupSingleCaseInsensitive(in, "proxyOpt"); err != nil {
			return nil, fmt.Errorf("serve/start rejected proxyOpt: %w", err)
		} else if exists && v != nil {
			pm, err := toStringMap(v)
			if err != nil {
				return nil, fmt.Errorf("serve/start invalid proxyOpt: %w", err)
			}
			if len(pm) > 0 {
				return nil, errors.New("serve/start rejected proxyOpt: auth proxy is disabled")
			}
		}
		if v, exists, err := lookupSingleCaseInsensitive(in, "auth_proxy", "authproxy"); err != nil {
			return nil, fmt.Errorf("serve/start rejected auth_proxy: %w", err)
		} else if exists && hasNonEmptyValue(v) {
			return nil, errors.New("serve/start rejected auth_proxy: auth proxy is disabled")
		}

		// Parse optional nested opt block.
		var optMap map[string]any
		if v, exists, err := lookupSingleCaseInsensitive(in, "opt"); err != nil {
			return nil, fmt.Errorf("serve/start rejected opt: %w", err)
		} else if exists && v != nil {
			optMap, err = toStringMap(v)
			if err != nil {
				return nil, fmt.Errorf("serve/start invalid opt: %w", err)
			}
		}

		// Reject no_auth, stdio, and authorized_keys in both flat and nested opt forms.
		if v, exists, err := lookupSingleCaseInsensitive(in, "no_auth", "noauth"); err != nil {
			return nil, fmt.Errorf("serve/start rejected no_auth: %w", err)
		} else if exists && isTruthy(v) {
			return nil, errors.New("serve/start rejected no_auth: authentication is required")
		}
		if v, exists, err := lookupSingleCaseInsensitive(optMap, "no_auth", "noauth"); err != nil {
			return nil, fmt.Errorf("serve/start rejected opt.no_auth: %w", err)
		} else if exists && isTruthy(v) {
			return nil, errors.New("serve/start rejected opt.no_auth: authentication is required")
		}
		if v, exists, err := lookupSingleCaseInsensitive(in, "stdio"); err != nil {
			return nil, fmt.Errorf("serve/start rejected stdio: %w", err)
		} else if exists && isTruthy(v) {
			return nil, errors.New("serve/start rejected stdio: stdio serve mode is disabled")
		}
		if v, exists, err := lookupSingleCaseInsensitive(optMap, "stdio"); err != nil {
			return nil, fmt.Errorf("serve/start rejected opt.stdio: %w", err)
		} else if exists && isTruthy(v) {
			return nil, errors.New("serve/start rejected opt.stdio: stdio serve mode is disabled")
		}
		if v, exists, err := lookupSingleCaseInsensitive(in, "authorized_keys", "authorizedkeys"); err != nil {
			return nil, fmt.Errorf("serve/start rejected authorized_keys: %w", err)
		} else if exists && hasNonEmptyValue(v) {
			return nil, errors.New("serve/start rejected authorized_keys: personal SSH keys are disabled")
		}
		if v, exists, err := lookupSingleCaseInsensitive(optMap, "authorized_keys", "authorizedkeys"); err != nil {
			return nil, fmt.Errorf("serve/start rejected opt.authorized_keys: %w", err)
		} else if exists && hasNonEmptyValue(v) {
			return nil, errors.New("serve/start rejected opt.authorized_keys: personal SSH keys are disabled")
		}

		switch serveType {
		case "sftp":
			// Determine effective addr (nested opt takes precedence over flat).
			var addrRaw any
			optAddr, hasOptAddr, err := lookupSingleCaseInsensitive(optMap, "addr", "listenaddr")
			if err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected opt.addr: %w", err)
			}
			flatAddr, hasFlatAddr, err := lookupSingleCaseInsensitive(in, "addr", "listenaddr")
			if err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected addr: %w", err)
			}
			if hasOptAddr {
				addrRaw = optAddr
			} else if hasFlatAddr {
				addrRaw = flatAddr
			}
			addrStr, ok := asNonEmptyString(addrRaw)
			if !ok {
				return nil, errors.New("serve/start sftp requires an explicit loopback addr (e.g. 127.0.0.1:0)")
			}
			if err := validateLoopbackAddr(addrStr, false); err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected addr %q: %w", addrStr, err)
			}

			// Require explicit non-empty user and pass (nested opt takes precedence).
			optUser, hasOptUser, err := lookupSingleCaseInsensitive(optMap, "user")
			if err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected opt.user: %w", err)
			}
			flatUser, hasFlatUser, err := lookupSingleCaseInsensitive(in, "user")
			if err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected user: %w", err)
			}
			optPass, hasOptPass, err := lookupSingleCaseInsensitive(optMap, "pass")
			if err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected opt.pass: %w", err)
			}
			flatPass, hasFlatPass, err := lookupSingleCaseInsensitive(in, "pass")
			if err != nil {
				return nil, fmt.Errorf("serve/start sftp rejected pass: %w", err)
			}
			var userRaw, passRaw any
			if hasOptUser {
				userRaw = optUser
			} else if hasFlatUser {
				userRaw = flatUser
			}
			if hasOptPass {
				passRaw = optPass
			} else if hasFlatPass {
				passRaw = flatPass
			}
			if _, ok := asNonEmptyString(userRaw); !ok {
				return nil, errors.New("serve/start sftp requires a non-empty user")
			}
			if _, ok := asNonEmptyString(passRaw); !ok {
				return nil, errors.New("serve/start sftp requires a non-empty pass")
			}

		case "http":
			// Validate addr if provided (may be string or slice of strings).
			if err := validateHttpAddrs(in, optMap); err != nil {
				return nil, fmt.Errorf("serve/start http rejected addr: %w", err)
			}

			// Parse optional vfsOpt block (nested overrides flat).
			var vfsMap map[string]any
			if v, exists, err := lookupSingleCaseInsensitive(in, "vfsOpt"); err != nil {
				return nil, fmt.Errorf("serve/start rejected vfsOpt: %w", err)
			} else if exists && v != nil {
				vfsMap, err = toStringMap(v)
				if err != nil {
					return nil, fmt.Errorf("serve/start invalid vfsOpt: %w", err)
				}
			}
			if v, exists, err := lookupSingleCaseInsensitive(in, "read_only", "readonly"); err != nil {
				return nil, fmt.Errorf("serve/start http rejected read_only: %w", err)
			} else if exists && isExplicitFalse(v) {
				return nil, errors.New("serve/start http is strictly read-only (read_only=false is forbidden)")
			}
			if v, exists, err := lookupSingleCaseInsensitive(vfsMap, "read_only", "readonly"); err != nil {
				return nil, fmt.Errorf("serve/start http rejected vfsOpt.ReadOnly: %w", err)
			} else if exists && isExplicitFalse(v) {
				return nil, errors.New("serve/start http is strictly read-only (vfsOpt.ReadOnly=false is forbidden)")
			}
			// Always enforce vfsOpt.ReadOnly = true (remove any case-variant first).
			for k := range in {
				if strings.EqualFold(k, "vfsOpt") && k != "vfsOpt" {
					delete(in, k)
				}
			}
			if vfsMap == nil {
				vfsMap = make(map[string]any)
			}
			for k := range vfsMap {
				if strings.EqualFold(k, "read_only") || strings.EqualFold(k, "readonly") {
					delete(vfsMap, k)
				}
			}
			vfsMap["ReadOnly"] = true
			in["vfsOpt"] = vfsMap
		}

		return orig(ctx, in)
	}
}

func validateHttpAddrs(in rc.Params, optMap map[string]any) error {
	var raw any
	var found bool
	optAddr, hasOptAddr, err := lookupSingleCaseInsensitive(optMap, "addr", "listenaddr")
	if err != nil {
		return err
	}
	if hasOptAddr {
		raw, found = optAddr, true
	} else if httpNested, exists, err := lookupSingleCaseInsensitive(optMap, "http"); err != nil {
		return err
	} else if exists && httpNested != nil {
		hm, err := toStringMap(httpNested)
		if err != nil {
			return err
		}
		if v, ok, err := lookupSingleCaseInsensitive(hm, "addr", "listenaddr"); err != nil {
			return err
		} else if ok {
			raw, found = v, true
		}
	}
	if !found {
		if v, exists, err := lookupSingleCaseInsensitive(in, "addr", "listenaddr"); err != nil {
			return err
		} else if exists {
			raw, found = v, true
		}
	}
	if !found || raw == nil {
		return nil
	}

	var addrs []string
	switch x := raw.(type) {
	case string:
		addrs = []string{x}
	case []string:
		addrs = x
	case []any:
		for _, elem := range x {
			s, ok := elem.(string)
			if !ok {
				return fmt.Errorf("expected string address element, got %T", elem)
			}
			addrs = append(addrs, s)
		}
	default:
		return fmt.Errorf("unexpected addr type %T", raw)
	}

	for _, a := range addrs {
		trimmed := strings.TrimSpace(a)
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "unix://") || filepath.IsAbs(trimmed) {
			return fmt.Errorf("unix sockets and file-path listeners are disabled: %q", a)
		}
	}
	return nil
}
