package procutil

import (
	"os"
	"testing"
	"time"
)

func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func TestHelperSleep(t *testing.T) {
	if os.Getenv("PROCUTIL_HELPER") != "1" {
		t.Skip("helper process only")
	}
	time.Sleep(time.Minute)
}
