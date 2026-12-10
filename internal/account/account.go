// Package account discovers local coding-agent homes and exposes a uniform
// registry of tool metadata (display label, aliases, env vars, resume flags).
// It reads only non-secret identity labels (e.g. .claude.json oauthAccount)
// and live-process files; it never touches credentials.
package account

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"
)

// Tool is the coding agent whose sessions an account holds.
type Tool string

const (
	Claude    Tool = "claude"     // Claude Code: ~/.claude/projects/<key>/<session>.jsonl
	Codex     Tool = "codex"      // Codex CLI: ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl
	Pi        Tool = "pi"         // Pi: ~/.pi/agent/sessions/--<cwd>--/<time>_<id>.jsonl
	Cursor    Tool = "cursor"     // Cursor CLI: ~/.cursor/projects/*/agent-transcripts
	CursorIDE Tool = "cursor-ide" // Cursor IDE: User/globalStorage/state.vscdb
	Grok      Tool = "grok"       // Grok Build: ~/.grok/agent-host/sessions/<id>/ & ~/.grok/sessions/<cwd>/<id>/updates.jsonl
	Gemini    Tool = "gemini"     // Gemini CLI: ~/.gemini/tmp/<proj>/chats/session-*.json[l]
	Kimi      Tool = "kimi"       // Kimi Code / kimi-cli: ~/.kimi/sessions/<hash>/<id>/
	OpenCode  Tool = "opencode"   // OpenCode: ~/.local/share/opencode/opencode.db (v1/v2) or storage/
	Omp       Tool = "omp"        // oh-my-pi: ~/.omp/agent/sessions/--<cwd>--/<time>_<id>.jsonl
	Droid     Tool = "droid"      // Factory Droid: ~/.factory/sessions/<slug>/<id>.jsonl
)

// ToolSpec describes a supported coding agent tool in one place so discovery,
// CLI parsing, rendering, and help text stay consistent as new platforms are
// added.
type ToolSpec struct {
	ID      Tool
	Label   string
	Rank    int
	Aliases []string
	EnvDir  string // override env var for ccli discovery (CCLI_*_DIRS)
}

var toolSpecs = []ToolSpec{
	{ID: Claude, Label: "Claude Code", Rank: 0, Aliases: []string{"claude", "claude-code", "cc"}, EnvDir: "CCLI_CONFIG_DIRS"},
	{ID: Codex, Label: "Codex", Rank: 1, Aliases: []string{"codex", "openai-codex"}, EnvDir: "CCLI_CODEX_DIRS"},
	{ID: Pi, Label: "Pi", Rank: 2, Aliases: []string{"pi", "pi-agent"}, EnvDir: "CCLI_PI_DIRS"},
	{ID: Cursor, Label: "Cursor CLI", Rank: 3, Aliases: []string{"cursor", "cursor-cli", "cursor-agent"}, EnvDir: "CCLI_CURSOR_DIRS"},
	{ID: CursorIDE, Label: "Cursor IDE", Rank: 4, Aliases: []string{"cursor-ide", "cursor-editor", "ide"}, EnvDir: "CCLI_CURSOR_IDE_DIRS"},
	{ID: Grok, Label: "Grok Build", Rank: 5, Aliases: []string{"grok", "grok-build", "grok-cli"}, EnvDir: "CCLI_GROK_DIRS"},
	{ID: Gemini, Label: "Gemini CLI", Rank: 6, Aliases: []string{"gemini", "gemini-cli"}, EnvDir: "CCLI_GEMINI_DIRS"},
	{ID: Kimi, Label: "Kimi Code", Rank: 7, Aliases: []string{"kimi", "kimi-code", "kimi-cli"}, EnvDir: "CCLI_KIMI_DIRS"},
	{ID: OpenCode, Label: "OpenCode", Rank: 8, Aliases: []string{"opencode", "open-code", "oc"}, EnvDir: "CCLI_OPENCODE_DIRS"},
	{ID: Omp, Label: "oh-my-pi", Rank: 9, Aliases: []string{"omp", "oh-my-pi", "ohmypi"}, EnvDir: "CCLI_OMP_DIRS"},
	{ID: Droid, Label: "Factory Droid", Rank: 10, Aliases: []string{"droid", "factory", "factory-droid"}, EnvDir: "CCLI_DROID_DIRS"},
}

// AllTools returns every supported tool spec in display rank order.
func AllTools() []ToolSpec {
	out := make([]ToolSpec, len(toolSpecs))
	copy(out, toolSpecs)
	return out
}

// ToolNames returns the canonical CLI tool ids in display rank order.
func ToolNames() []string {
	out := make([]string, len(toolSpecs))
	for i, s := range toolSpecs {
		out[i] = string(s.ID)
	}
	return out
}

// ParseTool resolves a canonical tool id or common alias (case-insensitive,
// ignoring dashes/spaces/underscores, inspired by magpie's AgentOf).
func ParseTool(raw string) (Tool, bool) {
	want := toolKey(raw)
	if want == "" {
		return "", false
	}
	for _, s := range toolSpecs {
		if toolKey(string(s.ID)) == want {
			return s.ID, true
		}
	}
	for _, s := range toolSpecs {
		if toolKey(s.Label) == want {
			return s.ID, true
		}
		for _, a := range s.Aliases {
			if toolKey(a) == want {
				return s.ID, true
			}
		}
	}
	return "", false
}

func toolKey(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// Label is the short name shown next to an account that has no email.
func (t Tool) Label() string {
	for _, s := range toolSpecs {
		if s.ID == t {
			return s.Label
		}
	}
	return "Claude Code"
}

// Account is one agent home or profile directory.
type Account struct {
	Name    string `json:"name"`
	Tool    Tool   `json:"tool"`
	Dir     string `json:"dir"`
	Email   string `json:"email,omitempty"`
	Org     string `json:"org,omitempty"`
	Billing string `json:"billing,omitempty"`
}

// Kind is the account's tool; an account made without one is a Claude Code
// config dir.
func (a Account) Kind() Tool {
	if a.Tool == "" {
		return Claude
	}
	return a.Tool
}

// SelectEnv names the environment variable that points the account's tool
// at its dir, and the value to give it. The value is empty for the tool's
// default dir (~/.claude, ~/.codex, etc.), where the variable must stay unset:
// Claude Code keys its login on whether CLAUDE_CONFIG_DIR is set at all.
func (a Account) SelectEnv() (name, value string) {
	var def string
	home, homeErr := os.UserHomeDir()
	switch a.Kind() {
	case Codex:
		name, def = "CODEX_HOME", filepath.Join(home, ".codex")
	case Pi:
		name, def = "PI_CODING_AGENT_DIR", filepath.Join(home, ".pi", "agent")
	case Grok:
		name, def = "GROK_HOME", filepath.Join(home, ".grok")
	case Gemini:
		// GEMINI_CLI_HOME points to the parent of .gemini.
		if homeErr == nil && filepath.Clean(a.Dir) == filepath.Join(home, ".gemini") {
			return "GEMINI_CLI_HOME", ""
		}
		if filepath.Base(filepath.Clean(a.Dir)) == ".gemini" {
			return "GEMINI_CLI_HOME", filepath.Dir(filepath.Clean(a.Dir))
		}
		return "", ""
	case Kimi:
		name, def = "KIMI_SHARE_DIR", filepath.Join(home, ".kimi")
	case OpenCode:
		// OpenCode uses XDG_DATA_HOME/opencode; avoid mutating XDG_DATA_HOME.
		return "", ""
	case Omp:
		name, def = "OMP_CODING_AGENT_DIR", filepath.Join(home, ".omp", "agent")
	case Droid:
		if homeErr == nil && filepath.Clean(a.Dir) == filepath.Join(home, ".factory") {
			return "FACTORY_HOME_OVERRIDE", ""
		}
		if filepath.Base(filepath.Clean(a.Dir)) == ".factory" {
			return "FACTORY_HOME_OVERRIDE", filepath.Dir(filepath.Clean(a.Dir))
		}
		return "", ""
	case Cursor, CursorIDE:
		// The CLI resumes with `agent --resume` and does not take a home
		// variable. The IDE has no resume command that reads this database.
		return "", ""
	default:
		name, def = "CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude")
	}
	if homeErr != nil || filepath.Clean(a.Dir) != filepath.Clean(def) {
		value = a.Dir
	}
	return name, value
}

// Live is a running Claude Code process, from <dir>/sessions/<pid>.json.
type Live struct {
	Account   string `json:"account"`
	PID       int    `json:"pid"`
	SessionID string `json:"session_id"`
	Status    string `json:"status,omitempty"`
	Cwd       string `json:"cwd,omitempty"`
}

// NameOf maps a config dir to its account name.
func NameOf(dir string) string {
	b := filepath.Base(filepath.Clean(dir))
	switch {
	case b == ".claude":
		return "default"
	case strings.HasPrefix(b, ".claude-"):
		return strings.TrimPrefix(b, ".claude-")
	}
	return b
}

// Discover lists all local agent homes across all supported tools.
// Per-tool CCLI_*_DIRS environment variables replace each search.
func Discover() ([]Account, error) { return discover(true) }

// DiscoverDirs is Discover without reading identities, for hot paths such as
// the status line wrapper.
func DiscoverDirs() ([]Account, error) { return discover(false) }

func discover(withIdentity bool) ([]Account, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	var out []Account
	names := map[string]bool{}
	add := func(a Account) {
		// Names identify accounts on the command line, so they must be unique.
		if names[a.Name] {
			a.Name += "-" + string(a.Tool)
		}
		if names[a.Name] {
			for i := 2; ; i++ {
				cand := fmt.Sprintf("%s-%d", a.Name, i)
				if !names[cand] {
					a.Name = cand
					break
				}
			}
		}
		names[a.Name] = true
		out = append(out, a)
	}
	for _, d := range dirsOf("CCLI_CONFIG_DIRS", filepath.Join(home, ".claude"), "projects") {
		a := Account{Name: NameOf(d), Tool: Claude, Dir: d}
		if withIdentity {
			a.Email, a.Org, a.Billing = identity(d, home)
		}
		add(a)
	}
	// Codex keeps the signed-in identity only in auth.json, next to its
	// credentials, so a Codex account has no email here.
	for _, d := range dirsOf("CCLI_CODEX_DIRS", filepath.Join(home, ".codex"), "sessions") {
		add(Account{Name: strings.TrimPrefix(filepath.Base(d), "."), Tool: Codex, Dir: d})
	}
	for _, d := range piDirs(home) {
		add(Account{Name: piName(d, home), Tool: Pi, Dir: d})
	}
	for _, d := range cursorDirs(home) {
		add(Account{Name: cursorName(d, home), Tool: Cursor, Dir: d})
	}
	for _, d := range cursorIDEDirs(home) {
		add(Account{Name: cursorIDEName(d, home), Tool: CursorIDE, Dir: d})
	}
	for _, d := range grokDirs(home) {
		add(Account{Name: grokName(d, home), Tool: Grok, Dir: d})
	}
	for _, d := range geminiDirs(home) {
		add(Account{Name: geminiName(d, home), Tool: Gemini, Dir: d})
	}
	for _, d := range kimiDirs(home) {
		add(Account{Name: kimiName(d, home), Tool: Kimi, Dir: d})
	}
	for _, d := range opencodeDirs(home) {
		add(Account{Name: opencodeName(d, home), Tool: OpenCode, Dir: d})
	}
	for _, d := range ompDirs(home) {
		add(Account{Name: ompName(d, home), Tool: Omp, Dir: d})
	}
	for _, d := range droidDirs(home) {
		add(Account{Name: droidName(d, home), Tool: Droid, Dir: d})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Tool != out[j].Tool {
			return toolRank(out[i].Tool) < toolRank(out[j].Tool)
		}
		if (out[i].Name == "default") != (out[j].Name == "default") {
			return out[i].Name == "default"
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// dirsOf lists the dirs named in the environment variable env (separated by
// the OS path list separator), or else base and its siblings base-*, keeping
// those that hold the folder need.
func dirsOf(env, base, need string) []string {
	var dirs []string
	if v := os.Getenv(env); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = append(dirs, base)
		more, _ := filepath.Glob(base + "-*")
		dirs = append(dirs, more...)
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		d = filepath.Clean(d)
		if seen[d] {
			continue
		}
		seen[d] = true
		if st, err := os.Stat(filepath.Join(d, need)); err == nil && st.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

// Find returns the account with this name.
func Find(accts []Account, name string) (Account, error) {
	for _, a := range accts {
		if a.Name == name {
			return a, nil
		}
	}
	names := make([]string, 0, len(accts))
	for _, a := range accts {
		names = append(names, a.Name)
	}
	return Account{}, errors.New("no account named " + strconv.Quote(name) + " (have: " + strings.Join(names, ", ") + ")")
}

// identity reads the display label of the signed-in account. Claude Code keeps
// .claude.json inside the config dir when CLAUDE_CONFIG_DIR is set, and at
// ~/.claude.json for the default dir.
func identity(dir, home string) (email, org, billing string) {
	paths := []string{filepath.Join(dir, ".claude.json")}
	if filepath.Clean(dir) == filepath.Join(home, ".claude") {
		paths = append(paths, filepath.Join(home, ".claude.json"))
	}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var v struct {
			OAuthAccount struct {
				EmailAddress     string `json:"emailAddress"`
				OrganizationName string `json:"organizationName"`
				BillingType      string `json:"billingType"`
			} `json:"oauthAccount"`
		}
		err = json.NewDecoder(f).Decode(&v)
		f.Close()
		if err == nil && v.OAuthAccount.EmailAddress != "" {
			return v.OAuthAccount.EmailAddress, v.OAuthAccount.OrganizationName, v.OAuthAccount.BillingType
		}
	}
	return "", "", ""
}

// LiveSessions lists running Claude Code processes across the accounts.
func LiveSessions(accts []Account) []Live {
	var out []Live
	for _, a := range accts {
		if a.Kind() != Claude {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(a.Dir, "sessions", "*.json"))
		for _, f := range files {
			pid, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(f), ".json"))
			if err != nil || pid <= 0 || !alive(pid) {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var v struct {
				SessionID string `json:"sessionId"`
				Status    string `json:"status"`
				Cwd       string `json:"cwd"`
			}
			if json.Unmarshal(b, &v) != nil || v.SessionID == "" {
				continue
			}
			out = append(out, Live{Account: a.Name, PID: pid, SessionID: v.SessionID, Status: v.Status, Cwd: v.Cwd})
		}
	}
	return out
}

func toolRank(t Tool) int {
	for _, s := range toolSpecs {
		if s.ID == t {
			return s.Rank
		}
	}
	return 99
}

// piDirs is ~/.pi/agent when it holds sessions/, plus PI_CODING_AGENT_DIR
// when that points somewhere else. CCLI_PI_DIRS replaces both.
func piDirs(home string) []string {
	base := filepath.Join(home, ".pi", "agent")
	if os.Getenv("CCLI_PI_DIRS") != "" {
		return dirsOf("CCLI_PI_DIRS", base, "sessions")
	}
	dirs := dirsOf("", base, "sessions")
	if extra := os.Getenv("PI_CODING_AGENT_DIR"); extra != "" {
		dirs = append(dirs, dirsOf("PI_CODING_AGENT_DIR", base, "sessions")...)
	}
	return dedupe(dirs)
}

func piName(dir, home string) string {
	if filepath.Clean(dir) == filepath.Join(home, ".pi", "agent") {
		return "pi"
	}
	return "pi-" + filepath.Base(filepath.Dir(dir))
}

// cursorDirs is ~/.cursor when it holds CLI transcripts or chat stores.
// CCLI_CURSOR_DIRS replaces the search. CURSOR_CONFIG_DIR is included only
// when it is a data dir (it usually holds cli-config.json, not transcripts).
func cursorDirs(home string) []string {
	base := filepath.Join(home, ".cursor")
	var dirs []string
	if v := os.Getenv("CCLI_CURSOR_DIRS"); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = []string{base}
		if extra := os.Getenv("CURSOR_CONFIG_DIR"); extra != "" {
			dirs = append(dirs, extra)
		}
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if cursorData(d) {
			out = append(out, d)
		}
	}
	return out
}

func cursorData(dir string) bool {
	for _, sub := range []string{"projects", "chats"} {
		if st, err := os.Stat(filepath.Join(dir, sub)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

func cursorName(dir, home string) string {
	if filepath.Clean(dir) == filepath.Join(home, ".cursor") {
		return "cursor"
	}
	return "cursor-" + filepath.Base(dir)
}

// cursorIDEDirs is the Cursor user directory that holds state.vscdb.
// CCLI_CURSOR_IDE_DIRS replaces the platform default.
func cursorIDEDirs(home string) []string {
	base := cursorUserDir(home)
	if os.Getenv("CCLI_CURSOR_IDE_DIRS") != "" {
		var out []string
		for _, d := range filepath.SplitList(os.Getenv("CCLI_CURSOR_IDE_DIRS")) {
			d = filepath.Clean(d)
			if ideDB(d) {
				out = append(out, d)
			}
		}
		return dedupe(out)
	}
	if ideDB(base) {
		return []string{base}
	}
	return nil
}

func cursorIDEName(dir, home string) string {
	if filepath.Clean(dir) == cursorUserDir(home) {
		return "cursor-ide"
	}
	return "cursor-ide-" + filepath.Base(dir)
}

func cursorUserDir(home string) string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "Cursor", "User")
	case "windows":
		root := os.Getenv("APPDATA")
		if root == "" {
			root = filepath.Join(home, "AppData", "Roaming")
		}
		return filepath.Join(root, "Cursor", "User")
	default:
		if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
			return filepath.Join(x, "Cursor", "User")
		}
		return filepath.Join(home, ".config", "Cursor", "User")
	}
}

func ideDB(dir string) bool {
	st, err := os.Stat(filepath.Join(dir, "globalStorage", "state.vscdb"))
	return err == nil && st.Mode().IsRegular()
}

// grokDirs discovers Grok Build homes (~/.grok, ~/.grok-*, $GROK_HOME) that
// hold agent-host/sessions/ or sessions/. CCLI_GROK_DIRS replaces the search.
func grokDirs(home string) []string {
	base := filepath.Join(home, ".grok")
	var dirs []string
	if v := os.Getenv("CCLI_GROK_DIRS"); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = append(dirs, base)
		if more, _ := filepath.Glob(base + "-*"); len(more) > 0 {
			dirs = append(dirs, more...)
		}
		if extra := strings.TrimSpace(os.Getenv("GROK_HOME")); extra != "" {
			dirs = append(dirs, extra)
		}
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if grokData(d) {
			out = append(out, d)
		}
	}
	return out
}

func grokData(dir string) bool {
	for _, sub := range []string{filepath.Join("agent-host", "sessions"), "sessions"} {
		if st, err := os.Stat(filepath.Join(dir, sub)); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

func grokName(dir, home string) string {
	clean := filepath.Clean(dir)
	if clean == filepath.Join(home, ".grok") {
		return "grok"
	}
	b := filepath.Base(clean)
	if strings.HasPrefix(b, ".grok-") {
		return "grok-" + strings.TrimPrefix(b, ".grok-")
	}
	return "grok-" + strings.TrimPrefix(b, ".")
}

// geminiDirs discovers Gemini CLI homes (~/.gemini, $GEMINI_CLI_HOME/.gemini)
// that hold tmp/ with chat sessions. CCLI_GEMINI_DIRS replaces the search.
func geminiDirs(home string) []string {
	base := filepath.Join(home, ".gemini")
	var dirs []string
	if v := os.Getenv("CCLI_GEMINI_DIRS"); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = append(dirs, base)
		if extra := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); extra != "" {
			dirs = append(dirs, filepath.Join(extra, ".gemini"))
		}
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if geminiData(d) {
			out = append(out, d)
		}
	}
	return out
}

func geminiData(dir string) bool {
	tmp := filepath.Join(dir, "tmp")
	if st, err := os.Stat(tmp); err != nil || !st.IsDir() {
		return false
	}
	for _, pat := range []string{"*/chats/session-*.json", "*/chats/session-*.jsonl"} {
		if m, _ := filepath.Glob(filepath.Join(tmp, pat)); len(m) > 0 {
			return true
		}
	}
	return false
}

func geminiName(dir, home string) string {
	clean := filepath.Clean(dir)
	if clean == filepath.Join(home, ".gemini") {
		return "gemini"
	}
	b := filepath.Base(clean)
	if b == ".gemini" {
		return "gemini-" + filepath.Base(filepath.Dir(clean))
	}
	return "gemini-" + strings.TrimPrefix(b, ".")
}

// kimiDirs discovers Kimi Code / kimi-cli homes (~/.kimi, $KIMI_SHARE_DIR)
// that hold sessions/. CCLI_KIMI_DIRS replaces the search.
func kimiDirs(home string) []string {
	base := filepath.Join(home, ".kimi")
	var dirs []string
	if v := os.Getenv("CCLI_KIMI_DIRS"); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = append(dirs, base)
		if more, _ := filepath.Glob(base + "-*"); len(more) > 0 {
			dirs = append(dirs, more...)
		}
		if extra := strings.TrimSpace(os.Getenv("KIMI_SHARE_DIR")); extra != "" {
			dirs = append(dirs, extra)
		}
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if st, err := os.Stat(filepath.Join(d, "sessions")); err == nil && st.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func kimiName(dir, home string) string {
	clean := filepath.Clean(dir)
	if clean == filepath.Join(home, ".kimi") {
		return "kimi"
	}
	b := filepath.Base(clean)
	if strings.HasPrefix(b, ".kimi-") {
		return "kimi-" + strings.TrimPrefix(b, ".kimi-")
	}
	return "kimi-" + strings.TrimPrefix(b, ".")
}

// opencodeDirs discovers OpenCode data dirs ($XDG_DATA_HOME/opencode,
// ~/.local/share/opencode) that hold opencode.db or storage/session/.
// CCLI_OPENCODE_DIRS replaces the search.
func opencodeDirs(home string) []string {
	base := opencodeDefaultDir(home)
	var dirs []string
	if v := os.Getenv("CCLI_OPENCODE_DIRS"); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = []string{base}
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if opencodeData(d) {
			out = append(out, d)
		}
	}
	return out
}

func opencodeDefaultDir(home string) string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "opencode")
	}
	return filepath.Join(home, ".local", "share", "opencode")
}

func opencodeData(dir string) bool {
	dbPath := filepath.Join(dir, "opencode.db")
	if p := os.Getenv("OPENCODE_DB"); p != "" && p != ":memory:" {
		if filepath.IsAbs(p) {
			dbPath = p
		} else {
			dbPath = filepath.Join(dir, p)
		}
	}
	if st, err := os.Stat(dbPath); err == nil && st.Mode().IsRegular() {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "storage", "session")); err == nil && st.IsDir() {
		return true
	}
	return false
}

func opencodeName(dir, home string) string {
	if filepath.Clean(dir) == filepath.Clean(opencodeDefaultDir(home)) {
		return "opencode"
	}
	return "opencode-" + filepath.Base(filepath.Clean(dir))
}

// ompDirs discovers oh-my-pi agent dirs (~/.omp/agent, profiles under
// ~/.omp/profiles/*/agent, and XDG_DATA_HOME/omp). CCLI_OMP_DIRS replaces
// the search.
func ompDirs(home string) []string {
	base := filepath.Join(home, ".omp", "agent")
	if os.Getenv("CCLI_OMP_DIRS") != "" {
		return dirsOf("CCLI_OMP_DIRS", base, "sessions")
	}
	var dirs []string
	dirs = append(dirs, base)
	if profiles, _ := filepath.Glob(filepath.Join(home, ".omp", "profiles", "*", "agent")); len(profiles) > 0 {
		dirs = append(dirs, profiles...)
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" && runtime.GOOS != "windows" {
		dirs = append(dirs, filepath.Join(d, "omp"))
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if st, err := os.Stat(filepath.Join(d, "sessions")); err == nil && st.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func ompName(dir, home string) string {
	clean := filepath.Clean(dir)
	if clean == filepath.Join(home, ".omp", "agent") {
		return "omp"
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" && clean == filepath.Join(d, "omp") {
		return "omp-xdg"
	}
	return "omp-" + filepath.Base(filepath.Dir(clean))
}

// droidDirs discovers Factory Droid homes (~/.factory,
// $FACTORY_HOME_OVERRIDE/.factory) that hold sessions/. CCLI_DROID_DIRS
// replaces the search.
func droidDirs(home string) []string {
	base := filepath.Join(home, ".factory")
	var dirs []string
	if v := os.Getenv("CCLI_DROID_DIRS"); v != "" {
		dirs = filepath.SplitList(v)
	} else {
		dirs = append(dirs, base)
		if extra := strings.TrimSpace(os.Getenv("FACTORY_HOME_OVERRIDE")); extra != "" {
			dirs = append(dirs, filepath.Join(extra, ".factory"))
		}
	}
	var out []string
	for _, d := range dedupe(dirs) {
		if st, err := os.Stat(filepath.Join(d, "sessions")); err == nil && st.IsDir() {
			out = append(out, d)
		}
	}
	return out
}

func droidName(dir, home string) string {
	clean := filepath.Clean(dir)
	if clean == filepath.Join(home, ".factory") {
		return "droid"
	}
	b := filepath.Base(clean)
	if b == ".factory" {
		return "droid-" + filepath.Base(filepath.Dir(clean))
	}
	return "droid-" + strings.TrimPrefix(b, ".")
}

func dedupe(dirs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		d = filepath.Clean(d)
		if d == "." || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
