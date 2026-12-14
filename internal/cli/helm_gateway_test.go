package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The image has CMD ["inz","serve"] and no ENTRYPOINT, so args would replace CMD and exec "gateway".
func TestHelmGatewayRunsInzGatewayViaCommand(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "helm", "instancez", "templates", "gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := string(b)
	if !strings.Contains(tpl, `command: ["inz", "gateway"]`) {
		t.Error(`gateway container must set command: ["inz", "gateway"]`)
	}
	if strings.Contains(tpl, "args:") {
		t.Error("gateway container must not set args; they would replace the image CMD")
	}
	if !strings.Contains(tpl, "terminationGracePeriodSeconds: 90") || !strings.Contains(tpl, "path: /ready") {
		t.Error("gateway needs the 90s drain grace period and a /ready probe")
	}
}
