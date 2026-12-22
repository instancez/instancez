package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var realtimeEnvRE = regexp.MustCompile(`INSTANCEZ_(?:GATEWAY|REALTIME)_[A-Z_]*[A-Z]`)

func envNames(t *testing.T, path string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, n := range realtimeEnvRE.FindAllString(string(b), -1) {
		out[n] = true
	}
	return out
}

func TestEnvDocsMatchCode(t *testing.T) {
	root := filepath.Join("..", "..")
	code := map[string]bool{}
	for _, f := range []string{
		"internal/cli/gateway.go",
		"internal/adapter/http/realtime_handler.go",
		"internal/realtime/limits.go",
		"internal/realtime/settings.go",
	} {
		for n := range envNames(t, filepath.Join(root, f)) {
			code[n] = true
		}
	}
	doc := envNames(t, filepath.Join(root, "docs/site/src/content/docs/deploy/env-vars.md"))
	if len(code) == 0 {
		t.Fatal("found no realtime env names in code")
	}
	for n := range code {
		if !doc[n] {
			t.Errorf("%s is read in code but missing from env-vars.md", n)
		}
	}
	for n := range doc {
		if !code[n] {
			t.Errorf("%s is documented in env-vars.md but not read in code", n)
		}
	}
}
