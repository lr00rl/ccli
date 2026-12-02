// Package query answers questions about the index. Every ccli view reads
// through a DB; the terminal renderer formats its results, and each result
// serializes as JSON. A consumer that wants an interface declares the one
// it uses, as the TUI does with its Source.
package query

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/cursorusage"
	"github.com/lr00rl/ccli/internal/store"
)

// Filter narrows a query. Zero values mean "no limit".
type Filter struct {
	Accounts []string       `json:"accounts,omitempty"`
	Since    time.Time      `json:"since,omitempty"`
	Until    time.Time      `json:"until,omitempty"`
	Project  string         `json:"project,omitempty"`
	Dirs     []string       `json:"dirs,omitempty"`  // started in one of these folders or below (see Under)
	Tools    []account.Tool `json:"tools,omitempty"` // only sessions of these agents
	Depth    int            `json:"depth,omitempty"` // Projects: group folders by their first Depth levels below the matched dir
	Model    string         `json:"model,omitempty"`
	Search   string         `json:"search,omitempty"`
	Sort     string         `json:"sort,omitempty"` // last, start, cost, tokens, active
	Limit    int            `json:"limit,omitempty"`
	Show     Visibility     `json:"show"`             // lists only: hidden sessions are left out unless asked for
	Drafts   bool           `json:"drafts,omitempty"` // sessions list: include empty Cursor IDE drafts
	Loc      *time.Location `json:"-"`
}

func (f Filter) loc() *time.Location {
	if f.Loc != nil {
		return f.Loc
	}
	return time.Local
}

func (f Filter) wantsAccount(a string) bool {
	if len(f.Accounts) == 0 {
		return true
	}
	for _, x := range f.Accounts {
		if x == a {
			return true
		}
	}
	return false
}

func (f Filter) sinceMS() int64 {
	if f.Since.IsZero() {
		return 0
	}
	return f.Since.UnixMilli()
}

func (f Filter) untilMS() int64 {
	if f.Until.IsZero() {
		return 1<<62 - 1
	}
	return f.Until.UnixMilli()
}

// Tokens counts tokens by kind.
type Tokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	WebSearch  int64 `json:"web_search,omitempty"`
}

// InOut is input plus output, the "tokens" figure shown in tables.
func (t Tokens) InOut() int64 { return t.Input + t.Output }

// All is every token kind.
func (t Tokens) All() int64 { return t.Input + t.Output + t.CacheRead + t.CacheWrite }

func (t *Tokens) add(o Tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.WebSearch += o.WebSearch
}

// Cost is a list-price estimate in USD.
type Cost struct {
	USD      float64 `json:"usd"`
	Unlogged float64 `json:"unlogged_usd"` // part from Claude Code's own totals beyond the transcript
	Unpriced int64   `json:"unpriced"`     // responses of models without a price, left out
}

func (c *Cost) add(o Cost) {
	c.USD += o.USD
	c.Unlogged += o.Unlogged
	c.Unpriced += o.Unpriced
}

// AccountSummary describes one account.
type AccountSummary struct {
	account.Account
	Sessions        int       `json:"sessions"`
	SessionsInRange int       `json:"sessions_in_range"`
	Transcripts     int       `json:"transcripts_on_disk"`
	LastActive      time.Time `json:"last_active,omitempty"`
	Tokens          Tokens    `json:"tokens"`
	Cost            Cost      `json:"cost"`
	Live            int       `json:"live"`
}

// SessionRow is one session in a list.
type SessionRow struct {
	Account      string       `json:"account"`
	Tool         account.Tool `json:"tool"`
	ID           string       `json:"id"`
	Title        string       `json:"title"`
	TitleSource  string       `json:"title_source"`  // custom, ai, summary, prompt, none
	Tag          string       `json:"tag,omitempty"` // a label given in ccli (see Tag)
	Cwd          string       `json:"cwd"`
	Project      string       `json:"project"`
	ProjectKey   string       `json:"project_key"`
	Started      time.Time    `json:"started"`
	Last         time.Time    `json:"last"`
	ActiveMS     int64        `json:"active_ms"`
	Prompts      int          `json:"prompts"`
	OtherPrompts int          `json:"other_prompts"`
	Replies      int          `json:"replies"`
	ToolCalls    int          `json:"tool_calls"`
	Models       []string     `json:"models"`
	Tokens       Tokens       `json:"tokens"`
	Cost         Cost         `json:"cost"`
	Subagents    int          `json:"subagents"`
	Runs         int          `json:"workflow_runs"`
	Leaves       int          `json:"leaves,omitempty"` // >1 when a Pi session has multiple branches
	Team         string       `json:"team,omitempty"`
	AgentName    string       `json:"agent_name,omitempty"`
	Live         bool         `json:"live"`
	CopiedFrom   string       `json:"copied_from,omitempty"` // account the newest copy or move into this one came from
	Hidden       bool         `json:"hidden,omitempty"`      // set aside with `ccli hide`; counted in totals, left out of lists
	Missing      bool         `json:"transcript_missing"`
	GitBranch    string       `json:"git_branch,omitempty"`
	Entrypoint   string       `json:"entrypoint,omitempty"`
	Version      string       `json:"version,omitempty"`
	// CursorBilled is the part of Cost that Cursor's usage page billed for a
	// pi session's Cursor replies (through cursor-bridge), its subagent runs
	// included; zero for other rows.
	CursorBilled float64 `json:"cursor_billed_usd,omitempty"`

	// A Cursor row's figures before billed usage was merged in. Account
	// totals and the dashboard add billed usage under the same rule.
	ownTokens Tokens
	ownCost   Cost
	// cursorUnpriced is how many of a pi row's replies were unpriced before
	// Cursor's billed usage covered them, so totals can take the same off.
	cursorUnpriced int64
}

// SessionPage is a filtered, sorted list of sessions.
type SessionPage struct {
	Filter   Filter       `json:"filter"`
	Sessions []SessionRow `json:"sessions"`
	Matched  int          `json:"matched"`
	Hidden   int          `json:"hidden"`           // hidden sessions in range that were left out
	Older    int          `json:"older,omitempty"`  // sessions the time window left out, when the page is empty
	Drafts   int          `json:"drafts,omitempty"` // empty Cursor IDE drafts left out of this list
	Tokens   Tokens       `json:"tokens"`
	Cost     Cost         `json:"cost"`
}

// DB answers queries from the index.
type DB struct {
	st    *store.Store
	accts []account.Account
	live  map[skey]account.Live // live process per account and session id

	cacheMu     sync.Mutex
	cache       map[string]*SessionDetail // by ref; nil unless CacheSessions was called
	branchCache map[string]*branchParsed  // by path+"\x00"+targetID; nil unless CacheSessions was called
	cacheGen    uint64                    // bumped when cached details go stale
	useOnce     sync.Once
	use         *cursorusage.Ledger
	linkMu      sync.Mutex
	links       *cursorLinks // nil until loaded; a failed load is tried again
	piMu        sync.Mutex
	pi          *piCursor // pi sessions' Cursor conversations; nil until loaded
}

// CacheSessions makes Session keep what it loads for the life of the DB, so
// a browser that reads one session many times builds its graph once. Call it
// before the DB is shared; details are read-only once built.
func (d *DB) CacheSessions() {
	d.cache = map[string]*SessionDetail{}
	d.branchCache = map[string]*branchParsed{}
}

// New builds a DB over the store.
func New(st *store.Store, accts []account.Account) *DB {
	// Keyed by account too: a session copied between accounts has the same
	// id in each, and a process runs only one of the copies.
	live := map[skey]account.Live{}
	for _, l := range account.LiveSessions(accts) {
		live[skey{l.Account, l.SessionID}] = l
	}
	return &DB{st: st, accts: accts, live: live}
}

func (d *DB) sql() *sql.DB { return d.st.DB() }

// Accounts known to the service.
func (d *DB) AccountList() []account.Account { return d.accts }

func ms(t int64) time.Time {
	if t == 0 {
		return time.Time{}
	}
	return time.UnixMilli(t)
}

func projectName(cwd, key string) string {
	if cwd != "" {
		return filepath.Base(cwd)
	}
	parts := strings.Split(strings.Trim(key, "-"), "-")
	return parts[len(parts)-1]
}

func title(custom, ai, summary, prompt string) (string, string) {
	switch {
	case custom != "":
		return oneLine(custom), "custom"
	case ai != "":
		return oneLine(ai), "ai"
	case summary != "":
		return oneLine(summary), "summary"
	case prompt != "":
		return oneLine(prompt), "prompt"
	}
	return "", "none"
}

// oneLine folds a title onto one line. A prompt pasted as a title can carry
// newlines, which break a table row, and terminal escapes, which act on the
// terminal that prints it.
func oneLine(s string) string {
	return strings.Join(strings.Fields(conv.Printable(s)), " ")
}

// ShortID is the first 8 characters of a session id, or all of a shorter one.
func ShortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// toolOf is the tool whose sessions account acct holds.
func (d *DB) toolOf(acct string) account.Tool {
	for _, a := range d.accts {
		if a.Name == acct {
			return a.Kind()
		}
	}
	return account.Claude
}
