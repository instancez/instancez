//go:build unix

package nodedeps

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledMatchesPin(t *testing.T) {
	pinned := `{"dependencies":{"@supabase/supabase-js":"2.0.0"}}`
	for name, tc := range map[string]struct {
		pkg, installed string
		want           bool
	}{
		"same version":    {pinned, `{"version":"2.0.0"}`, true},
		"other version":   {pinned, `{"version":"1.0.0"}`, false},
		"not installed":   {pinned, "", false},
		"broken manifest": {pinned, `{`, false},
		"no pin":          {`{}`, "", false},
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "package.json"), tc.pkg)
		if tc.installed != "" {
			write(t, filepath.Join(dir, "node_modules/@supabase/supabase-js/package.json"), tc.installed)
		}
		if got := installed(dir); got != tc.want {
			t.Errorf("%s: installed = %v, want %v", name, got, tc.want)
		}
	}
}

func TestEnsureSkipsNpmWhenInstalled(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "package.json"), `{"dependencies":{"@supabase/supabase-js":"2.0.0"}}`)
	write(t, filepath.Join(dir, "node_modules/@supabase/supabase-js/package.json"), `{"version":"2.0.0"}`)
	t.Setenv("PATH", "")
	if err := Ensure(context.Background(), dir); err != nil {
		t.Fatalf("Ensure ran npm: %v", err)
	}
}

func TestEnsureReportsInstallFailure(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "package.json"), `{}`)
	t.Setenv("PATH", "")
	if err := Ensure(context.Background(), dir); err == nil {
		t.Fatal("want an error when npm cannot run")
	}
}
