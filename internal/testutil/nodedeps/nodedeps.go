//go:build unix

// Package nodedeps installs a test harness's npm dependencies.
package nodedeps

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// Ensure runs `npm ci` in dir unless the pinned supabase-js is already there.
func Ensure(ctx context.Context, dir string) error {
	// Test packages run in parallel and share the harness directory.
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	if installed(dir) {
		return nil
	}
	cmd := exec.CommandContext(ctx, "npm", "ci", "--no-audit", "--no-fund", "--loglevel=error")
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stderr, os.Stderr
	return cmd.Run()
}

func installed(dir string) bool {
	var want struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	var got struct {
		Version string `json:"version"`
	}
	read := func(v any, path ...string) bool {
		raw, err := os.ReadFile(filepath.Join(append([]string{dir}, path...)...))
		return err == nil && json.Unmarshal(raw, v) == nil
	}
	return read(&want, "package.json") &&
		read(&got, "node_modules", "@supabase", "supabase-js", "package.json") &&
		got.Version == want.Dependencies["@supabase/supabase-js"]
}
