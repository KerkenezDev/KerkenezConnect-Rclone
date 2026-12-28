package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/rclone/rclone/cmd/serve/proxy"
	servesftp "github.com/rclone/rclone/cmd/serve/sftp"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	libhttp "github.com/rclone/rclone/lib/http"
)

func TestRegisteredBackendsOnlyLocalAndSftp(t *testing.T) {
	applyHardening()

	names := make([]string, 0, len(fs.Registry))
	for _, r := range fs.Registry {
		names = append(names, r.Name)
	}
	sort.Strings(names)

	want := []string{"local", "sftp"}
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] {
		t.Fatalf("registered backends = %v, want %v", names, want)
	}
}

func TestRegisteredServeTypesOnlyHttpAndSftp(t *testing.T) {
	applyHardening()

	call := rc.Calls.Get("serve/types")
	if call == nil {
		t.Fatal("serve/types not registered")
	}
	out, err := call.Fn(context.Background(), rc.Params{})
	if err != nil {
		t.Fatalf("serve/types failed: %v", err)
	}
	rawTypes, ok := out["types"].([]string)
	if !ok {
		t.Fatalf("serve/types returned unexpected type %T: %v", out["types"], out["types"])
	}
	sort.Strings(rawTypes)
	want := []string{"http", "sftp"}
	if len(rawTypes) != len(want) || rawTypes[0] != want[0] || rawTypes[1] != want[1] {
		t.Fatalf("serve/types = %v, want %v", rawTypes, want)
	}
}

func TestDangerousDefaultsClearedAndTemplateEmbedded(t *testing.T) {
	applyHardening()

	if servesftp.Opt.AuthorizedKeys != "" {
		t.Fatalf("sftp.Opt.AuthorizedKeys = %q, want empty", servesftp.Opt.AuthorizedKeys)
	}
	if proxy.Opt.AuthProxy != "" {
		t.Fatalf("proxy.Opt.AuthProxy = %q, want empty", proxy.Opt.AuthProxy)
	}
	if info, err := fs.Find("local"); err != nil || info == nil {
		t.Fatalf("local backend not found: %v", err)
	} else {
		for _, opt := range info.Options {
			if opt.Name == "skip_links" && opt.Default != true {
				t.Fatalf("local skip_links default = %v, want true", opt.Default)
			}
			if opt.Name == "copy_links" && opt.Default != false {
				t.Fatalf("local copy_links default = %v, want false", opt.Default)
			}
			if opt.Name == "links" && opt.Default != false {
				t.Fatalf("local links default = %v, want false", opt.Default)
			}
		}
	}

	tplBytes, err := libhttp.Assets.ReadFile("templates/index.html")
	if err != nil {
		t.Fatalf("failed reading embedded template from libhttp.Assets: %v", err)
	}
	tpl := string(tplBytes)
	if strings.Contains(tpl, "http://") || strings.Contains(tpl, "https://") {
		t.Fatal("embedded template must contain zero external URLs")
	}
	if !strings.Contains(tpl, "Kerkenez Connect LAN Share") {
		t.Fatal("embedded template missing Kerkenez branding")
	}
}

func TestRcRegistryAllowlistAndNoAuthDisabled(t *testing.T) {
	applyHardening()

	forbidden := []string{
		"options/set",
		"options/get",
		"core/command",
		"backend/command",
		"config/setpath",
		"config/create",
		"config/update",
		"config/delete",
		"config/dump",
		"operations/purge",
		"operations/delete",
		"operations/deletefile",
		"sync/move",
		"rc/panic",
		"rc/fatal",
		"rc/noop",
	}
	for _, path := range forbidden {
		if rc.Calls.Get(path) != nil {
			t.Errorf("forbidden RC endpoint %q is still registered", path)
		}
	}

	required := []string{"core/obscure", "kc/info", "serve/start", "operations/list", "sync/copy", "sync/sync"}
	for _, path := range required {
		if rc.Calls.Get(path) == nil {
			t.Errorf("required RC endpoint %q is missing", path)
		}
	}

	for _, call := range rc.Calls.List() {
		if call.NoAuth {
			t.Errorf("RC endpoint %q has NoAuth=true, want false", call.Path)
		}
	}

	// Verify core/obscure works.
	obsOut, err := rc.Calls.Get("core/obscure").Fn(context.Background(), rc.Params{"clear": "secret-pass-123"})
	if err != nil {
		t.Fatalf("core/obscure failed: %v", err)
	}
	if obscured, ok := obsOut["obscured"].(string); !ok || obscured == "" || obscured == "secret-pass-123" {
		t.Fatalf("unexpected core/obscure output: %#v", obsOut)
	}

	// Verify kc/info works and fs.Version is normalized (no -DEV suffix).
	if strings.HasSuffix(fs.Version, "-DEV") {
		t.Fatalf("fs.Version should not end with -DEV: %q", fs.Version)
	}
	infoOut, err := rc.Calls.Get("kc/info").Fn(context.Background(), rc.Params{})
	if err != nil {
		t.Fatalf("kc/info failed: %v", err)
	}
	if infoOut["upstreamRcloneVersion"] != fs.Version {
		t.Fatalf("kc/info upstreamRcloneVersion = %v, want %q", infoOut["upstreamRcloneVersion"], fs.Version)
	}
	if infoOut["kcVersion"] != kcVersion {
		t.Fatalf("kc/info kcVersion = %v, want %q", infoOut["kcVersion"], kcVersion)
	}
}

func TestValidateRcdStartupAndCLIArgs(t *testing.T) {
	applyHardening()

	valid := func() rc.Options {
		var o rc.Options
		o.HTTP.ListenAddr = []string{"127.0.0.1:0"}
		o.Auth.BasicUser = "kc"
		o.Auth.BasicPass = "pw"
		return o
	}

	okOpt := valid()
	if err := validateRcdStartup(&okOpt, nil); err != nil {
		t.Fatalf("expected valid rcd config to pass, got: %v", err)
	}

	badCases := []struct {
		name   string
		mutate func(*rc.Options)
		args   []string
	}{
		{"positional files arg", func(*rc.Options) {}, []string{"C:/tmp"}},
		{"rc-files flag", func(o *rc.Options) { o.Files = "C:/tmp" }, nil},
		{"rc-serve flag", func(o *rc.Options) { o.Serve = true }, nil},
		{"rc-no-auth flag", func(o *rc.Options) { o.NoAuth = true }, nil},
		{"missing auth", func(o *rc.Options) { o.Auth.BasicUser = ""; o.Auth.BasicPass = "" }, nil},
		{"wildcard cors", func(o *rc.Options) { o.HTTP.AllowOrigin = "*" }, nil},
		{"empty listen addr", func(o *rc.Options) { o.HTTP.ListenAddr = nil }, nil},
		{"0.0.0.0 bind", func(o *rc.Options) { o.HTTP.ListenAddr = []string{"0.0.0.0:5572"} }, nil},
		{"lan ip bind", func(o *rc.Options) { o.HTTP.ListenAddr = []string{"192.168.1.5:5572"} }, nil},
		{"bare port bind", func(o *rc.Options) { o.HTTP.ListenAddr = []string{":5572"} }, nil},
		{"ipv6 wildcard", func(o *rc.Options) { o.HTTP.ListenAddr = []string{"[::]:5572"} }, nil},
		{"unix socket", func(o *rc.Options) { o.HTTP.ListenAddr = []string{"unix:///tmp/rc.sock"} }, nil},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			o := valid()
			tc.mutate(&o)
			if err := validateRcdStartup(&o, tc.args); err == nil {
				t.Fatalf("expected validateRcdStartup to reject %s", tc.name)
			}
		})
	}

	// All commands (including rcd) must reject dangerous CLI flags unconditionally.
	for _, args := range [][]string{
		{"version", "--rc"},
		{"serve", "http", "--rc-no-auth", "."},
		{"--rc-serve", "version"},
		{"--rc-files=C:/tmp", "version"},
		{"--config", "rcd", "version", "--rc"},
		{"rcd", "--rc"},
		{"rcd", "--rc-no-auth"},
		{"rcd", "--rc-serve"},
		{"rcd", "--rc-files=C:/tmp"},
		{"rcd", "--rc-web-gui"},
		{"rcd", "-L"},
		{"rcd", "-vL"},
		{"rcd", "--copy-links"},
		{"rcd", "--local-copy-links"},
		{"rcd", "--links"},
		{"rcd", "--local-links"},
		{"rcd", "--password-command=cmd"},
		{"rcd", "--metadata-mapper=cmd"},
	} {
		if err := validateCLIArgs(args); err == nil {
			t.Errorf("validateCLIArgs(%v) expected error, got nil", args)
		}
	}
	if err := validateCLIArgs([]string{"rcd", "--rc-addr=127.0.0.1:0", "--rc-user=u", "--rc-pass=p"}); err != nil {
		t.Errorf("validateCLIArgs(rcd) unexpected error: %v", err)
	}
	if err := validateCLIArgs([]string{"version"}); err != nil {
		t.Errorf("validateCLIArgs(version) unexpected error: %v", err)
	}
}

func TestValidateFsStringAndSftpExecBlock(t *testing.T) {
	applyHardening()

	validLocal := []string{
		"C:/tmp/share",
		":local,skip_links=true:C:/tmp/share",
		":local,copy_links=false,links=false:C:/tmp/share",
	}
	for _, s := range validLocal {
		if err := validateFsString(s, false); err != nil {
			t.Errorf("expected valid local fs %q, got error: %v", s, err)
		}
	}

	validSftp := []string{
		":sftp,host=127.0.0.1,port=2222,user=u,pass=abc:",
		":sftp,host=\"::1\",port=2222,user=u,pass=abc,chunk_size=32k:",
		":sftp,host=localhost,port=2222,user=u,pass=abc,disable_hashcheck=true:",
	}
	for _, s := range validSftp {
		if err := validateFsString(s, true); err != nil {
			t.Errorf("expected valid sftp fs %q, got error: %v", s, err)
		}
		if err := validateFsString(s, false); err == nil {
			t.Errorf("expected sftp fs %q to be rejected when allowSftp=false", s)
		}
	}

	rejected := []string{
		"",
		":local,copy_links=true:C:/tmp",
		":local,links=true:C:/tmp",
		":local,global.password_command=cmd:C:/tmp",
		":sftp,host=127.0.0.1,ssh=calc.exe:",
		":sftp,host=127.0.0.1,key_file=C:/Users/me/.ssh/id_rsa:",
		":sftp,host=127.0.0.1,known_hosts_file=C:/tmp/kh:",
		":sftp,host=127.0.0.1,md5sum_command=evil:",
		":sftp,host=127.0.0.1,sha1sum_command=evil:",
		":sftp,host=192.168.1.50,port=22,user=u,pass=abc:",
		":sftp,port=22,user=u,pass=abc:",
		":s3,provider=AWS:",
		"myremote:bucket",
	}
	for _, s := range rejected {
		if err := validateFsString(s, true); err == nil {
			t.Errorf("expected fs string %q to be rejected, got nil", s)
		}
	}
}

func TestWrappedServeStartRejections(t *testing.T) {
	applyHardening()

	called := false
	wrapped := wrapServeStart(func(_ context.Context, _ rc.Params) (rc.Params, error) {
		called = true
		return rc.Params{"id": "ok"}, nil
	})

	rejectCases := []struct {
		name string
		in   rc.Params
	}{
		{"unsupported type", rc.Params{"type": "ftp", "fs": "C:/tmp"}},
		{"proxyOpt nested", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p", "proxyOpt": rc.Params{"AuthProxy": "calc.exe"}}},
		{"auth_proxy flat", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p", "auth_proxy": "calc.exe"}},
		{"no_auth flat", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "no_auth": true}},
		{"no_auth nested", rc.Params{"type": "sftp", "fs": "C:/tmp", "opt": rc.Params{"addr": "127.0.0.1:0", "NoAuth": true}}},
		{"stdio flat", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p", "stdio": true}},
		{"stdio nested", rc.Params{"type": "sftp", "fs": "C:/tmp", "opt": rc.Params{"addr": "127.0.0.1:0", "Stdio": true}}},
		{"authorized_keys flat", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p", "authorized_keys": "~/.ssh/authorized_keys"}},
		{"authorized_keys nested", rc.Params{"type": "sftp", "fs": "C:/tmp", "opt": rc.Params{"addr": "127.0.0.1:0", "AuthorizedKeys": "C:/keys"}}},
		{"sftp non-loopback flat", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "0.0.0.0:2022", "user": "u", "pass": "p"}},
		{"sftp non-loopback nested", rc.Params{"type": "sftp", "fs": "C:/tmp", "opt": rc.Params{"addr": "192.168.1.5:2022", "user": "u", "pass": "p"}}},
		{"sftp missing addr", rc.Params{"type": "sftp", "fs": "C:/tmp", "user": "u", "pass": "p"}},
		{"sftp missing pass", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u"}},
		{"http writable flat", rc.Params{"type": "http", "fs": "C:/tmp", "addr": "127.0.0.1:0", "read_only": false}},
		{"http writable nested", rc.Params{"type": "http", "fs": "C:/tmp", "addr": "127.0.0.1:0", "vfsOpt": rc.Params{"ReadOnly": false}}},
		{"local copy_links", rc.Params{"type": "sftp", "fs": ":local,copy_links=true:C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p"}},
		{"local links", rc.Params{"type": "http", "fs": ":local,links=true:C:/tmp", "addr": "127.0.0.1:0"}},
		{"sftp fs rejected", rc.Params{"type": "http", "fs": ":sftp,host=127.0.0.1,port=2222,user=u,pass=p:", "addr": "127.0.0.1:0"}},
		{"dup addr and ListenAddr", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "ListenAddr": "0.0.0.0:2022", "user": "u", "pass": "p"}},
		{"dup no_auth and NoAuth", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p", "no_auth": false, "NoAuth": true}},
		{"dup read_only and ReadOnly", rc.Params{"type": "http", "fs": "C:/tmp", "addr": "127.0.0.1:0", "read_only": true, "ReadOnly": false}},
		{"dup authorized_keys and AuthorizedKeys", rc.Params{"type": "sftp", "fs": "C:/tmp", "addr": "127.0.0.1:0", "user": "u", "pass": "p", "authorized_keys": "", "AuthorizedKeys": "~/.ssh/authorized_keys"}},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 20; i++ {
				called = false
				if _, err := wrapped(context.Background(), tc.in); err == nil {
					t.Fatalf("expected serve/start to reject %s (iter %d)", tc.name, i)
				}
				if called {
					t.Fatalf("underlying serve/start was invoked for %s (iter %d)", tc.name, i)
				}
			}
		})
	}

	// Valid http call forces vfsOpt.ReadOnly = true.
	called = false
	httpIn := rc.Params{"type": "http", "fs": ":local,skip_links=true:C:/tmp", "addr": "127.0.0.1:0"}
	if _, err := wrapped(context.Background(), httpIn); err != nil {
		t.Fatalf("expected valid http serve/start to pass, got: %v", err)
	}
	if !called {
		t.Fatal("expected underlying serve/start to be called for valid http")
	}
	vfsMap, ok := httpIn["vfsOpt"].(map[string]any)
	if !ok || vfsMap["ReadOnly"] != true {
		t.Fatalf("expected vfsOpt.ReadOnly=true, got %#v", httpIn["vfsOpt"])
	}
}

func TestWindowsJunctionCannotEscapeShareRoot(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific NTFS junction test")
	}
	applyHardening()

	base := t.TempDir()
	shareRoot := filepath.Join(base, "share")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(shareRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shareRoot, "safe.txt"), []byte("safe"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	junctionPath := filepath.Join(shareRoot, "escape_link")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junctionPath, outsideDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, string(out))
	}

	listCall := rc.Calls.Get("operations/list")
	if listCall == nil {
		t.Fatal("operations/list missing")
	}
	out, err := listCall.Fn(context.Background(), rc.Params{
		"fs":     ":local,skip_links=true:" + filepath.ToSlash(shareRoot),
		"remote": "",
		"opt":    rc.Params{"recurse": true},
	})
	if err != nil {
		t.Fatalf("operations/list failed: %v", err)
	}
	raw := filepath.ToSlash(strings.ToLower(string(mustJSON(t, out))))
	if strings.Contains(raw, "secret.txt") {
		t.Fatalf("NTFS junction escaped share root! output: %s", raw)
	}
	if !strings.Contains(raw, "safe.txt") {
		t.Fatalf("expected safe.txt in listing, got: %s", raw)
	}

	// Verify :local,copy_links=true: is rejected.
	if _, err := listCall.Fn(context.Background(), rc.Params{
		"fs":     ":local,copy_links=true:" + filepath.ToSlash(shareRoot),
		"remote": "",
	}); err == nil {
		t.Fatal("expected operations/list to reject copy_links=true")
	}
}
