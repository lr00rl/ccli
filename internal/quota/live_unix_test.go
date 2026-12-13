//go:build !windows

package quota

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lr00rl/ccli/internal/account"
)

// A tool that started a child and never answers is killed with its child
// when the check times out: nothing it started outlives the check.
func TestCheckKillsWhatTheToolStarted(t *testing.T) {
	root, bin, out := liveEnv(t)
	fakeTool(t, bin, "codex", "sleep 30 &\necho $! > \"$FAKE_OUT\"\nsleep 30\n")
	c := Checker{WorkDir: filepath.Join(root, "work"), Timeout: 400 * time.Millisecond}
	_, err := c.Check(context.Background(), account.Account{Name: "codex", Tool: account.Codex, Dir: filepath.Join(root, ".codex")})
	if err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("check: %v", err)
	}
	b, _ := os.ReadFile(out)
	pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
	if perr != nil {
		t.Fatalf("child pid %q", b)
	}
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("child %d outlived the check", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
