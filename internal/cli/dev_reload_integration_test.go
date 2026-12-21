//go:build integration

package cli

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/instancez/instancez/internal/testutil/procutil"
)

const reloadBaseYAML = "version: 1\nproject:\n  name: reload\n"

const reloadTableYAML = reloadBaseYAML + `tables:
  notes:
    fields:
      - name: id
        type: bigserial
        primary_key: true
      - name: body
        type: text
`

func reloadTestPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func restStatus(port int, table string) int {
	req, _ := http.NewRequest("GET", fmt.Sprintf("http://127.0.0.1:%d/rest/v1/%s", port, table), nil)
	req.Header.Set("apikey", "inz_secret_reloadtest")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

func waitStatus(port int, table string, want int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if restStatus(port, table) == want {
			return true
		}
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

// `inz dev` must hot-reload a config saved the way most editors (and Claude
// Code's Edit tool) save: write a temp file, then rename it over the original.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

var (
	inzBinOnce sync.Once
	inzBinPath string
	inzBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if inzBinPath != "" {
		os.RemoveAll(filepath.Dir(inzBinPath))
	}
	os.Exit(code)
}

// buildInz builds cmd/inz once per test run and shares it.
func buildInz(t *testing.T) string {
	t.Helper()
	inzBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "inz-bin")
		if err != nil {
			inzBinErr = err
			return
		}
		inzBinPath = filepath.Join(dir, "inz")
		if out, err := exec.Command("go", "build", "-o", inzBinPath, "../../cmd/inz").CombinedOutput(); err != nil {
			inzBinErr = fmt.Errorf("build inz: %w\n%s", err, out)
		}
	})
	if inzBinErr != nil {
		t.Fatal(inzBinErr)
	}
	return inzBinPath
}

// startDev runs `inz dev --embedded-pg` in proj and returns once the HTTP server answers.
func startDev(t *testing.T, proj string) (port int, logs *lockedBuffer) {
	return startDevWith(t, proj, []string{"--embedded-pg"}, nil)
}

// startDevWith is startDev with extra flags and env (e.g. an external DSN instead of --embedded-pg).
func startDevWith(t *testing.T, proj string, flags, env []string) (port int, logs *lockedBuffer) {
	t.Helper()
	port = reloadTestPort(t)
	logs = &lockedBuffer{}
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command, go_subproc_rule-subproc
	cmd := exec.Command(buildInz(t), append([]string{"dev", "--port", fmt.Sprint(port)}, flags...)...)
	cmd.Dir = proj
	cmd.Env = append(os.Environ(), "INSTANCEZ_TELEMETRY_DISABLED=1", "INSTANCEZ_SECRET_KEY=inz_secret_reloadtest", "INSTANCEZ_PUBLISHABLE_KEY=inz_publishable_reloadtest")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout, cmd.Stderr = logs, logs
	procutil.DieWithParent(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopGroup(cmd) })

	// Any non-zero status means the server is up (unknown table is 404).
	deadline := time.Now().Add(3 * time.Minute)
	for restStatus(port, "notes") == 0 {
		if time.Now().After(deadline) {
			if strings.Contains(logs.String(), "embedded") && isEmbeddedPGEnvLimitation(fmt.Errorf("%s", logs.String())) {
				t.Skip("embedded Postgres unavailable in this environment")
			}
			t.Fatalf("server did not start:\n%s", logs.String())
		}
		time.Sleep(500 * time.Millisecond)
	}
	return port, logs
}

func TestDevHotReload_AtomicRenameSave(t *testing.T) {
	proj := t.TempDir()
	cfgPath := filepath.Join(proj, "instancez.yaml")
	if err := os.WriteFile(cfgPath, []byte(reloadBaseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	port, logs := startDev(t, proj)
	if got := restStatus(port, "notes"); got != 404 {
		t.Fatalf("notes before reload = %d, want 404", got)
	}
	if _, err := os.Stat(filepath.Join(proj, "functions")); !os.IsNotExist(err) {
		t.Fatalf("inz dev created functions/ in a project without functions (stat err = %v)", err)
	}

	// functions/ created after boot arms the watcher; removing and recreating it still reloads.
	fnDir := filepath.Join(proj, "functions")
	reloads := func() int { return strings.Count(logs.String(), "functions: code change detected") }
	waitReloads := func(want int) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); reloads() < want; time.Sleep(200 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("functions reloads = %d, want %d\n%s", reloads(), want, logs.String())
			}
		}
	}
	if err := os.Mkdir(fnDir, 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(fnDir, "a.js"), []byte("// 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitReloads(1)
	if err := os.RemoveAll(fnDir); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := os.Mkdir(fnDir, 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(fnDir, "b.js"), []byte("// 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitReloads(2)

	tmp := filepath.Join(proj, ".instancez.yaml.tmp")
	if err := os.WriteFile(tmp, []byte(reloadTableYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, cfgPath); err != nil {
		t.Fatal(err)
	}
	if !waitStatus(port, "notes", 200, 20*time.Second) {
		t.Fatalf("rename-style save did not reload config (notes = %d)\n%s", restStatus(port, "notes"), logs.String())
	}

	// An invalid save keeps the last good config serving.
	atomicWrite := func(content string) {
		if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, cfgPath); err != nil {
			t.Fatal(err)
		}
	}
	atomicWrite("version: 1\ntables: [not: valid\n")
	time.Sleep(2 * time.Second)
	if got := restStatus(port, "notes"); got != 200 {
		t.Fatalf("notes after invalid save = %d, want 200 (last good config kept)", got)
	}

	// The watch survives the failed save: a following good save still applies.
	atomicWrite(reloadBaseYAML)
	// notes dropped from config; dev mode allows destructive drops.
	if !waitStatus(port, "notes", 404, 20*time.Second) {
		t.Fatalf("save after invalid save did not reload (notes = %d)\n%s", restStatus(port, "notes"), logs.String())
	}
}

// A reload whose migration fails must say so, keep serving the old schema, and not claim success.
func TestDevHotReload_MigrationFailureNotReportedAsSuccess(t *testing.T) {
	proj := t.TempDir()
	cfgPath := filepath.Join(proj, "instancez.yaml")
	if err := os.WriteFile(cfgPath, []byte(reloadBaseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	port, logs := startDev(t, proj)
	if err := os.WriteFile(cfgPath, []byte(reloadTableYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitStatus(port, "notes", 200, 20*time.Second) {
		t.Fatalf("notes not served after good reload\n%s", logs.String())
	}

	// REST serves the new table before the watcher logs the reload, so wait for that line before marking the offset.
	for end := time.Now().Add(20 * time.Second); !strings.Contains(logs.String(), "config reloaded successfully"); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("good reload never logged success\n%s", logs.String())
		}
	}
	offset := len(logs.String())
	bad := reloadTableYAML + "    rls_enabled: true\n    rls:\n      - operations: [select]\n        using: \"owner_id = auth.uid()\"\n"
	if err := os.WriteFile(cfgPath, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	const want = "migration failed, still running last applied config"
	end := time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String()[offset:], want) {
		if time.Now().After(end) {
			t.Fatalf("fallback line not logged\n%s", logs.String()[offset:])
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(time.Second)
	if strings.Contains(logs.String()[offset:], "config reloaded successfully") {
		t.Fatalf("failed reload reported as success\n%s", logs.String()[offset:])
	}
	if got := restStatus(port, "notes"); got != 200 {
		t.Fatalf("notes after failed reload = %d, want 200", got)
	}
}

func TestDev_PortInUseFailsBeforePostgres(t *testing.T) {
	bin := buildInz(t)
	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "instancez.yaml"), []byte(reloadBaseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := l.Addr().(*net.TCPAddr).Port

	var logs lockedBuffer
	// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command, go_subproc_rule-subproc
	cmd := exec.Command(bin, "dev", "--embedded-pg", "--port", fmt.Sprint(port))
	cmd.Dir = proj
	cmd.Env = append(os.Environ(), "INSTANCEZ_TELEMETRY_DISABLED=1")
	cmd.Stdout, cmd.Stderr = &logs, &logs
	procutil.DieWithParent(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("inz dev exited 0 on a busy port\n%s", logs.String())
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("inz dev did not fail fast\n%s", logs.String())
	}
	out := logs.String()
	if !strings.Contains(out, fmt.Sprintf("port %d is already in use", port)) {
		t.Fatalf("missing busy-port message:\n%s", out)
	}
	if strings.Contains(out, "Starting embedded Postgres") {
		t.Fatalf("Postgres boot started before the port check:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(proj, "pgdata")); !os.IsNotExist(err) {
		t.Fatalf("pgdata/ created despite busy port (stat err = %v)", err)
	}
}

// An external DSN (with a password) must never be echoed in the startup banner or logs.
func TestDev_ExternalDSNNotPrintedInBanner(t *testing.T) {
	// nosemgrep -- test-only password for a throwaway embedded Postgres
	const password = "s3cretPw-9f2c"
	_, dsn := startPGOrSkip(t, devOptions{pgDataDir: t.TempDir()})
	execPG(t, dsn, "ALTER USER postgres PASSWORD '"+password+"'")
	external := strings.Replace(dsn, "postgres:postgres@", "postgres:"+password+"@", 1)

	proj := t.TempDir()
	if err := os.WriteFile(filepath.Join(proj, "instancez.yaml"), []byte(reloadBaseYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	_, logs := startDevWith(t, proj, nil, []string{"INSTANCEZ_DATABASE_URL=" + external})

	out := logs.String()
	if !strings.Contains(out, "Connected") {
		t.Fatalf("dev did not print its banner:\n%s", out)
	}
	for _, leak := range []string{"postgres://", password} {
		if strings.Contains(out, leak) {
			t.Fatalf("dev output leaks %q:\n%s", leak, out)
		}
	}
}

func TestDevHotReload_IncludedFile(t *testing.T) {
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, "tables"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "instancez.yaml"), []byte(reloadBaseYAML+"include: [\"tables/*.yaml\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := "tables:\n  base:\n    fields:\n      - {name: id, type: bigserial, primary_key: true}\n"
	if err := os.WriteFile(filepath.Join(proj, "tables", "base.yaml"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	port, logs := startDev(t, proj)
	if !waitStatus(port, "base", 200, 20*time.Second) {
		t.Fatalf("included table base = %d, want 200\n%s", restStatus(port, "base"), logs.String())
	}

	notes := "tables:\n  notes:\n    fields:\n      - {name: id, type: bigserial, primary_key: true}\n"
	if err := os.WriteFile(filepath.Join(proj, "tables", "notes.yaml"), []byte(notes), 0o644); err != nil {
		t.Fatal(err)
	}
	if !waitStatus(port, "notes", 200, 20*time.Second) {
		t.Fatalf("new included file did not reload (notes = %d)\n%s", restStatus(port, "notes"), logs.String())
	}
}

// stopGroup sends SIGTERM to cmd's process group and SIGKILLs it if it hangs.
func stopGroup(cmd *exec.Cmd) {
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(90 * time.Second): // 10s HTTP drain plus pg_ctl's 60s stop wait
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
	}
}
