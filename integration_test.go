package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	return b
}

type rcTestClient struct {
	baseURL string
	user    string
	pass    string
	http    *http.Client
}

func (c *rcTestClient) call(t *testing.T, endpoint string, body map[string]any) (int, map[string]any) {
	t.Helper()
	if body == nil {
		body = map[string]any{}
	}
	data := mustJSON(t, body)
	req, err := http.NewRequest(http.MethodPost, c.baseURL+strings.TrimLeft(endpoint, "/"), bytes.NewReader(data))
	if err != nil {
		t.Fatalf("NewRequest(%s): %v", endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.user != "" || c.pass != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("POST %s failed: %v", endpoint, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if len(bytes.TrimSpace(raw)) > 0 && strings.Contains(ct, "application/json") {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("POST %s invalid JSON (status %d): %s", endpoint, resp.StatusCode, string(raw))
		}
	}
	return resp.StatusCode, out
}

func (c *rcTestClient) mustCall(t *testing.T, endpoint string, body map[string]any) map[string]any {
	t.Helper()
	status, out := c.call(t, endpoint, body)
	if status != http.StatusOK {
		t.Fatalf("POST %s returned %d: %v", endpoint, status, out)
	}
	return out
}

func TestEngineEndToEndLoopbackIntegration(t *testing.T) {
	tmp := t.TempDir()
	binPath := filepath.Join(tmp, "rclone-kc.exe")

	buildCmd := exec.Command("go", "build", "-trimpath", "-o", binPath, ".")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	// Verify CLI startup guardrails reject unsafe rcd flags.
	for _, args := range [][]string{
		{"rcd", "--rc-addr=0.0.0.0:0", "--rc-user=u", "--rc-pass=p"},
		{"rcd", "--rc-addr=127.0.0.1:0", "--rc-no-auth"},
		{"version", "--rc"},
	} {
		guardCmd := exec.Command(binPath, args...)
		if err := guardCmd.Run(); err == nil {
			t.Fatalf("expected %v to exit non-zero", args)
		}
	}

	// Isolated empty config and cache dirs.
	cfgPath := filepath.Join(tmp, "rclone.conf")
	if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(tmp, "cache")
	shareDir := filepath.Join(tmp, "share")
	destCopyDir := filepath.Join(tmp, "dest-copy")
	destSyncDir := filepath.Join(tmp, "dest-sync")
	backupDir := filepath.Join(tmp, "backup-trash")
	for _, d := range []string{cacheDir, shareDir, destCopyDir, destSyncDir, backupDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(shareDir, "hello.txt"), []byte("hello from kc-rclone"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shareDir, "sub_keep.txt"), []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shareDir, "R&D & Notes.txt"), []byte("ampersand test"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Pre-populate destSyncDir with one stale file and one differing file for dry-run + backupDir verification.
	if err := os.WriteFile(filepath.Join(destSyncDir, "stale.txt"), []byte("delete me"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destSyncDir, "hello.txt"), []byte("old version"), 0o600); err != nil {
		t.Fatal(err)
	}

	const rcUser = "kcuser"
	const rcPass = "kcrandompass99"

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath,
		"rcd",
		"--rc-addr=127.0.0.1:0",
		"--rc-user="+rcUser,
		"--rc-pass="+rcPass,
		"--config="+cfgPath,
		"--cache-dir="+cacheDir,
		"--use-json-log",
		"--log-level=NOTICE",
	)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start rclone-kc rcd: %v", err)
	}
	var procErr error
	procDone := make(chan struct{})
	go func() {
		procErr = cmd.Wait()
		close(procDone)
	}()
	defer func() {
		select {
		case <-procDone:
		default:
			_ = cmd.Process.Kill()
			<-procDone
		}
	}()

	// Discover ephemeral loopback RC URL from --use-json-log output.
	urlCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			var entry struct {
				Msg string `json:"msg"`
			}
			if json.Unmarshal([]byte(line), &entry) == nil {
				const prefix = "Serving remote control on "
				if strings.HasPrefix(entry.Msg, prefix) {
					u := strings.TrimSpace(strings.TrimPrefix(entry.Msg, prefix))
					select {
					case urlCh <- u:
					default:
					}
				}
			}
		}
	}()

	var baseURL string
	select {
	case baseURL = <-urlCh:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for rcd JSON startup log with ephemeral port")
	}
	if !strings.HasPrefix(baseURL, "http://127.0.0.1:") {
		t.Fatalf("unexpected RC URL %q", baseURL)
	}
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}

	unauth := &rcTestClient{baseURL: baseURL, http: &http.Client{Timeout: 10 * time.Second}}
	if status, _ := unauth.call(t, "core/version", nil); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated core/version returned %d, want 401", status)
	}

	client := &rcTestClient{
		baseURL: baseURL,
		user:    rcUser,
		pass:    rcPass,
		http:    &http.Client{Timeout: 15 * time.Second},
	}

	// Verify serve/types, config/providers, kc/info, and forbidden endpoint 404.
	typesOut := client.mustCall(t, "serve/types", nil)
	if got := fmt.Sprint(typesOut["types"]); got != "[http sftp]" && got != "[sftp http]" {
		t.Fatalf("unexpected serve/types: %v", typesOut)
	}
	providersOut := client.mustCall(t, "config/providers", nil)
	providersRaw := string(mustJSON(t, providersOut))
	if !strings.Contains(providersRaw, `"local"`) || !strings.Contains(providersRaw, `"sftp"`) || strings.Contains(providersRaw, `"crypt"`) {
		t.Fatalf("unexpected config/providers (want only local & sftp): %s", providersRaw)
	}
	infoOut := client.mustCall(t, "kc/info", nil)
	upstreamVer, _ := infoOut["upstreamRcloneVersion"].(string)
	if upstreamVer == "" || strings.HasSuffix(upstreamVer, "-DEV") {
		t.Fatalf("unexpected upstreamRcloneVersion (empty or -DEV): %v", infoOut)
	}
	if status, _ := client.call(t, "options/set", nil); status != http.StatusNotFound {
		t.Fatalf("options/set returned %d, want 404", status)
	}
	if status, _ := client.call(t, "core/command", nil); status != http.StatusNotFound {
		t.Fatalf("core/command returned %d, want 404", status)
	}
	// Verify _config.Links and flat links are blocked via live HTTP RC (jobs.NewJob path).
	if status, out := client.call(t, "operations/list", map[string]any{
		"fs":      ":local,skip_links=true:" + filepath.ToSlash(shareDir),
		"_config": map[string]any{"Links": true},
	}); status == http.StatusOK {
		t.Fatalf("expected _config.Links=true to be rejected, got 200: %v", out)
	}
	if status, out := client.call(t, "operations/list", map[string]any{
		"fs":    ":local,skip_links=true:" + filepath.ToSlash(shareDir),
		"links": true,
	}); status == http.StatusOK {
		t.Fatalf("expected flat links=true to be rejected, got 200: %v", out)
	}

	// Obscure an ephemeral SFTP password via built-in core/obscure.
	const sftpUser = "ephemeral-user"
	const sftpPass = "ephemeral-secret-42"
	obsOut := client.mustCall(t, "core/obscure", map[string]any{"clear": sftpPass})
	obscured, _ := obsOut["obscured"].(string)
	if obscured == "" {
		t.Fatalf("core/obscure returned empty obscured value: %v", obsOut)
	}

	// Start loopback KC-to-KC SFTP serve.
	sftpStart := client.mustCall(t, "serve/start", map[string]any{
		"type":   "sftp",
		"fs":     ":local,skip_links=true:" + filepath.ToSlash(shareDir),
		"addr":   "127.0.0.1:0",
		"user":   sftpUser,
		"pass":   sftpPass,
		"vfsOpt": map[string]any{"ReadOnly": true},
	})
	sftpID, _ := sftpStart["id"].(string)
	sftpAddr, _ := sftpStart["addr"].(string)
	if sftpID == "" || !strings.HasPrefix(sftpAddr, "127.0.0.1:") {
		t.Fatalf("unexpected sftp serve/start response: %v", sftpStart)
	}
	sftpPort := strings.TrimPrefix(sftpAddr, "127.0.0.1:")
	sftpFs := fmt.Sprintf(":sftp,host=127.0.0.1,port=%s,user=%s,pass=%s:", sftpPort, sftpUser, obscured)

	// Verify operations/list & operations/stat over ephemeral :sftp string.
	listOut := client.mustCall(t, "operations/list", map[string]any{
		"fs":     sftpFs,
		"remote": "",
		"opt":    map[string]any{"recurse": false, "noMimeType": true},
	})
	if !strings.Contains(string(mustJSON(t, listOut)), "hello.txt") {
		t.Fatalf("operations/list missing hello.txt: %v", listOut)
	}
	statOut := client.mustCall(t, "operations/stat", map[string]any{
		"fs":     sftpFs,
		"remote": "hello.txt",
	})
	if !strings.Contains(string(mustJSON(t, statOut)), "hello.txt") {
		t.Fatalf("operations/stat missing hello.txt: %v", statOut)
	}

	// Verify sync/copy.
	client.mustCall(t, "sync/copy", map[string]any{
		"srcFs": sftpFs,
		"dstFs": ":local,skip_links=true:" + filepath.ToSlash(destCopyDir),
	})
	copied, err := os.ReadFile(filepath.Join(destCopyDir, "hello.txt"))
	if err != nil || string(copied) != "hello from kc-rclone" {
		t.Fatalf("sync/copy result mismatch: err=%v got=%q", err, string(copied))
	}

	// Verify sync/sync dry-run preview reports pending delete + update without modifying destSyncDir.
	dryOut := client.mustCall(t, "sync/sync", map[string]any{
		"srcFs":        sftpFs,
		"dstFs":        ":local,skip_links=true:" + filepath.ToSlash(destSyncDir),
		"combined":     true,
		"missingOnSrc": true,
		"missingOnDst": true,
		"differ":       true,
		"_config":      map[string]any{"DryRun": true},
	})
	dryJSON := string(mustJSON(t, dryOut))
	if !strings.Contains(dryJSON, "stale.txt") || !strings.Contains(dryJSON, "hello.txt") {
		t.Fatalf("sync/sync dry-run missing expected entries: %s", dryJSON)
	}
	if _, err := os.Stat(filepath.Join(destSyncDir, "stale.txt")); err != nil {
		t.Fatal("dry-run should not have deleted stale.txt")
	}

	// Verify live sync/sync with external non-overlapping _config.BackupDir.
	client.mustCall(t, "sync/sync", map[string]any{
		"srcFs": sftpFs,
		"dstFs": ":local,skip_links=true:" + filepath.ToSlash(destSyncDir),
		"_config": map[string]any{
			"BackupDir": ":local,skip_links=true:" + filepath.ToSlash(backupDir),
		},
	})
	if _, err := os.Stat(filepath.Join(destSyncDir, "stale.txt")); !os.IsNotExist(err) {
		t.Fatal("expected stale.txt to be removed from destSyncDir after live sync")
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "stale.txt")); err != nil || string(b) != "delete me" {
		t.Fatalf("expected stale.txt in backupDir, err=%v got=%q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "hello.txt")); err != nil || string(b) != "old version" {
		t.Fatalf("expected old hello.txt in backupDir, err=%v got=%q", err, string(b))
	}

	// Verify operations/check, core/stats, core/bwlimit, serve/stop.
	client.mustCall(t, "operations/check", map[string]any{
		"srcFs": sftpFs,
		"dstFs": ":local,skip_links=true:" + filepath.ToSlash(destSyncDir),
	})
	client.mustCall(t, "core/stats", nil)
	client.mustCall(t, "core/bwlimit", map[string]any{"rate": "50M"})
	client.mustCall(t, "core/bwlimit", map[string]any{"rate": "off"})
	client.mustCall(t, "serve/stop", map[string]any{"id": sftpID})

	// Ensure isolated rclone.conf remained completely untouched (empty).
	if info, err := os.Stat(cfgPath); err != nil || info.Size() != 0 {
		t.Fatalf("isolated rclone.conf was modified: err=%v size=%d", err, info.Size())
	}

	// Start Open LAN Web Serve with tokenized baseurl and read-only enforcement.
	const tokenPath = "/s/test-token-123456"
	httpStart := client.mustCall(t, "serve/start", map[string]any{
		"type":    "http",
		"fs":      ":local,skip_links=true:" + filepath.ToSlash(shareDir),
		"addr":    "127.0.0.1:0",
		"baseurl": tokenPath,
	})
	httpID, _ := httpStart["id"].(string)
	httpAddr, _ := httpStart["addr"].(string)
	if httpID == "" || httpAddr == "" {
		t.Fatalf("unexpected http serve/start response: %v", httpStart)
	}
	webBase := "http://" + httpAddr
	webClient := &http.Client{Timeout: 10 * time.Second}

	for _, badPath := range []string{"/", "/wrong"} {
		resp, err := webClient.Get(webBase + badPath)
		if err != nil {
			t.Fatalf("GET %s failed: %v", badPath, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s returned %d, want 404", badPath, resp.StatusCode)
		}
	}

	resp, err := webClient.Get(webBase + tokenPath + "/")
	if err != nil {
		t.Fatalf("GET token root failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET token root returned %d, want 200", resp.StatusCode)
	}
	html := string(bodyBytes)
	if !strings.Contains(html, "Kerkenez Connect LAN Share") || !strings.Contains(html, "Read-Only") {
		t.Fatal("HTTP directory listing did not render embedded Kerkenez template")
	}
	if strings.Contains(html, "http://") || strings.Contains(html, "https://") {
		t.Fatal("HTTP directory listing contains external URLs")
	}
	if strings.Contains(html, `class="goup"`) || strings.Contains(html, ".. (Parent folder)") {
		t.Fatal("HTTP root directory listing must not contain a broken parent-folder link")
	}
	if !strings.Contains(html, "R&amp;D &amp; Notes.txt") {
		t.Fatal("HTTP directory listing missing properly escaped R&D & Notes.txt")
	}
	if strings.Contains(html, "&amp;amp;") {
		t.Fatal("HTTP directory listing contains double-escaped HTML entities")
	}
	if !strings.Contains(html, `datetime="20`) || !strings.Contains(html, `Z"`) {
		t.Fatal("HTTP directory listing timestamps are not formatted as RFC3339 UTC")
	}

	// Verify file download (including URL-encoded ampersand filename).
	ampResp, err := webClient.Get(webBase + tokenPath + "/R%26D%20%26%20Notes.txt")
	if err != nil {
		t.Fatalf("GET R&D & Notes.txt failed: %v", err)
	}
	ampBytes, _ := io.ReadAll(ampResp.Body)
	ampResp.Body.Close()
	if ampResp.StatusCode != http.StatusOK || string(ampBytes) != "ampersand test" {
		t.Fatalf("GET R&D & Notes.txt mismatch: status=%d body=%q", ampResp.StatusCode, string(ampBytes))
	}

	// Verify standard file download.
	fResp, err := webClient.Get(webBase + tokenPath + "/hello.txt")
	if err != nil {
		t.Fatalf("GET hello.txt failed: %v", err)
	}
	fBytes, _ := io.ReadAll(fResp.Body)
	fResp.Body.Close()
	if fResp.StatusCode != http.StatusOK || string(fBytes) != "hello from kc-rclone" {
		t.Fatalf("GET hello.txt mismatch: status=%d body=%q", fResp.StatusCode, string(fBytes))
	}

	// Verify HTTP write verbs are blocked (405 Method Not Allowed).
	for _, verb := range []string{http.MethodPut, http.MethodDelete, http.MethodPost} {
		req, _ := http.NewRequest(verb, webBase+tokenPath+"/x.txt", strings.NewReader("nope"))
		r, err := webClient.Do(req)
		if err != nil {
			t.Fatalf("%s failed: %v", verb, err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("%s returned %d, want 405", verb, r.StatusCode)
		}
	}

	client.mustCall(t, "serve/stop", map[string]any{"id": httpID})

	// Graceful shutdown via core/quit.
	client.mustCall(t, "core/quit", nil)
	select {
	case <-procDone:
		if procErr != nil {
			t.Fatalf("core/quit exited with error: %v", procErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("rclone-kc rcd did not exit after core/quit")
	}
}
