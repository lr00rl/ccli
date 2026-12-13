package account

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseTool(t *testing.T) {
	cases := []struct {
		in   string
		want Tool
		ok   bool
	}{
		{"claude", Claude, true},
		{"Claude Code", Claude, true},
		{"CC", Claude, true},
		{"codex", Codex, true},
		{"pi", Pi, true},
		{"cursor", Cursor, true},
		{"cursor-ide", CursorIDE, true},
		{"Cursor IDE", CursorIDE, true},
		{"grok", Grok, true},
		{"Grok Build", Grok, true},
		{"grok-cli", Grok, true},
		{"gemini", Gemini, true},
		{"Gemini-CLI", Gemini, true},
		{"kimi", Kimi, true},
		{"kimi-code", Kimi, true},
		{"opencode", OpenCode, true},
		{"oc", OpenCode, true},
		{"omp", Omp, true},
		{"oh-my-pi", Omp, true},
		{"droid", Droid, true},
		{"Factory Droid", Droid, true},
		{"cline", Cline, true},
		{"Cline CLI", Cline, true},
		{"qoder", Qoder, true},
		{"qodercli", Qoder, true},
		{"workbuddy", WorkBuddy, true},
		{"codebuddy", CodeBuddy, true},
		{"agy", Agy, true},
		{"antigravity", Agy, true},
		{"devin", Devin, true},
		{"hermes", Hermes, true},
		{"dsh", Dsh, true},
		{"deepseek-harness", Dsh, true},
		{"zcode", ZCode, true},
		{"stepcode", StepCode, true},
		{"step", StepCode, true},
		{"", "", false},
		{"nonexistent", "", false},
	}
	for _, c := range cases {
		got, ok := ParseTool(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ParseTool(%q) = (%q, %v), want (%q, %v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestDiscoverNewPlatforms(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Clear any explicit overrides from the host environment.
	for _, spec := range AllTools() {
		t.Setenv(spec.EnvDir, "")
	}
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("CURSOR_CONFIG_DIR", "")
	t.Setenv("GROK_HOME", "")
	t.Setenv("GEMINI_CLI_HOME", "")
	t.Setenv("KIMI_SHARE_DIR", "")
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("OPENCODE_DB", "")
	t.Setenv("FACTORY_HOME_OVERRIDE", "")

	// Grok
	mkdir(t, filepath.Join(home, ".grok", "agent-host", "sessions"))
	// Gemini (requires at least one chat file)
	gChat := filepath.Join(home, ".gemini", "tmp", "demo", "chats", "session-2026-04-03T10-00-abcd1234.json")
	mkdir(t, filepath.Dir(gChat))
	writeFile(t, gChat, `{}`)
	// Kimi
	mkdir(t, filepath.Join(home, ".kimi", "sessions"))
	// OpenCode (storage dir)
	mkdir(t, filepath.Join(home, ".local", "share", "opencode", "storage", "session"))
	// omp
	mkdir(t, filepath.Join(home, ".omp", "agent", "sessions"))
	// Droid
	mkdir(t, filepath.Join(home, ".factory", "sessions"))

	accts, err := Discover()
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	byTool := map[Tool]Account{}
	for _, a := range accts {
		byTool[a.Tool] = a
	}
	for _, want := range []Tool{Grok, Gemini, Kimi, OpenCode, Omp, Droid} {
		if _, ok := byTool[want]; !ok {
			t.Errorf("Discover missed tool %q (got %+v)", want, accts)
		}
	}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}
