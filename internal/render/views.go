package render

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/query"
)

// Accounts prints the account table.
func (t Term) Accounts(rows []query.AccountSummary, days int) {
	span := "all time"
	if days > 0 {
		span = fmt.Sprintf("last %d days", days)
	}
	var cells [][]string
	for _, a := range rows {
		email := a.Email
		switch {
		case email != "":
		case a.Kind() == account.Claude:
			email = t.dim("(not signed in)")
		default:
			// These tools keep the signed-in identity next to credentials, which ccli does not read.
			email = t.dim(a.Kind().Label())
		}
		live := ""
		if a.Live > 0 {
			live = t.paint(cLive, fmt.Sprintf("● %d", a.Live))
		}
		cells = append(cells, []string{
			t.bold(a.Name), email, ShortHome(a.Dir),
			fmt.Sprintf("%d", a.Sessions), fmt.Sprintf("%d", a.SessionsInRange),
			Num(a.Tokens.InOut()), Num(a.Tokens.CacheRead), t.money(USD(a.Cost.USD)),
			t.Ago(a.LastActive), live,
		})
	}
	t.table([]column{
		{title: "ACCOUNT"}, {title: "EMAIL", flex: true, min: 14}, {title: "DIR", flex: true, min: 10},
		{title: "SESSIONS", right: true}, {title: "ACTIVE", right: true},
		{title: "TOKENS", right: true}, {title: "CACHE READ", right: true}, {title: "COST", right: true},
		{title: "LAST"}, {title: "LIVE"},
	}, cells)
	if t.Verbose {
		t.println()
		for _, a := range rows {
			t.printf("%s  %s\n", t.bold(a.Name), a.Dir)
			t.printf("  %s in · %s out · %s cache read · %s cache write · %s\n",
				Num(a.Tokens.Input), Num(a.Tokens.Output), Num(a.Tokens.CacheRead), Num(a.Tokens.CacheWrite), USD(a.Cost.USD))
		}
	}
	t.println(t.dim(fmt.Sprintf("ACTIVE, TOKENS, CACHE READ and COST cover the %s. List price is used for token-logged tools; Cursor cost is the billed amount from the usage page.", span)))
}

// Sessions prints a session list.
func (t Term) Sessions(p query.SessionPage, showAccount bool) {
	if t.Verbose {
		t.sessionDetails(p, showAccount)
		return
	}
	if len(p.Sessions) == 0 {
		if p.Older > 0 && !p.Filter.Since.IsZero() {
			t.printf("No sessions since %s. %d older: pass --days 0\n", p.Filter.Since.In(t.Loc).Format("2006-01-02"), p.Older)
		} else {
			t.println("No sessions match.")
		}
		t.draftsLeftOut(p.Drafts)
		return
	}
	cols := []column{{title: "LAST"}}
	if showAccount {
		cols = append(cols, column{title: "ACCOUNT"})
	}
	// A TAG column after ID, only when some session has a tag.
	tagged := false
	for _, s := range p.Sessions {
		tagged = tagged || s.Tag != ""
	}
	cols = append(cols, column{title: "ID"})
	if tagged {
		cols = append(cols, column{title: "TAG", flex: true, min: 6})
	}
	cols = append(cols,
		column{title: "PROJECT", flex: true, min: 8}, column{title: "TITLE", flex: true, min: 16},
		column{title: "MODEL", flex: true, min: 8}, column{title: "ACTIVE", right: true},
		column{title: "TOKENS", right: true}, column{title: "CACHED", right: true}, column{title: "COST", right: true},
	)
	var rows [][]string
	copies := false
	for _, s := range p.Sessions {
		copies = copies || showAccount && s.CopiedFrom != ""
		r := []string{t.Ago(s.Last)}
		if showAccount {
			r = append(r, t.accountCell(s))
		}
		// The mark stands apart from the id, so a double-click selects
		// the id alone.
		id := query.ShortID(s.ID)
		switch {
		case s.Live:
			id = t.paint(cLive, id+" ●")
		case s.Missing:
			id = t.dim(id + " ×")
		}
		ttl := s.Title
		if ttl == "" {
			ttl = t.dim("(untitled)")
		}
		if s.AgentName != "" {
			ttl = t.dim("["+s.AgentName+"] ") + ttl
		}
		if n := s.Subagents; n > 0 {
			ttl += t.dim(fmt.Sprintf(" +%d agents", n))
		}
		if s.Leaves > 1 {
			ttl += t.dim(fmt.Sprintf(" +%d branches", s.Leaves))
		}
		r = append(r, id)
		if tagged {
			r = append(r, t.tag(s.Tag))
		}
		r = append(r, s.Project, ttl, shortModels(s.Models), Dur(s.ActiveMS),
			Num(s.Tokens.InOut()), Num(s.Tokens.CacheRead), t.money(costText(s.Cost)))
		rows = append(rows, r)
	}
	if t.fits(cols, rows) {
		t.table(cols, rows)
	} else {
		t.narrowSessions(p.Sessions, showAccount, tagged)
	}
	more := ""
	if p.Matched > len(p.Sessions) {
		more = fmt.Sprintf(", showing %d (use -n)", len(p.Sessions))
	}
	count := plural(p.Matched, "session")
	if p.Filter.Show == query.HiddenOnly {
		count = plural(p.Matched, "hidden session")
	}
	t.packed(" · ", count+more, Num(p.Tokens.InOut())+" tokens", Num(p.Tokens.CacheRead)+" cached",
		costText(p.Cost)+" "+priceWord(p.Sessions))
	if p.Hidden > 0 {
		t.println(t.dim(fmt.Sprintf("%s left out: ccli sessions --hidden lists them", plural(p.Hidden, "hidden session"))))
	}
	if p.Drafts > 0 {
		t.draftsLeftOut(p.Drafts)
	}
	legend := []string{"● running", "× transcript deleted (history kept)", "+ unpriced models left out"}
	if copies {
		legend = append(legend, "← copied from that account")
	}
	t.packed("   ", legend...)
}

// packed prints items dimmed, joined by sep, starting a new line before an
// item that would pass the terminal's width.
func (t Term) packed(sep string, items ...string) {
	line := ""
	for _, it := range items {
		switch {
		case line == "":
			line = it
		case width(line)+width(sep)+width(it) > t.Width:
			t.println(t.dim(line))
			line = it
		default:
			line += sep + it
		}
	}
	if line != "" {
		t.println(t.dim(line))
	}
}

// accountCell names the session's account and, for a session ccli copied or
// moved in, the account it came from.
// narrowSessions lists sessions two lines each when the table does not fit
// the terminal: when, account, id, tag and cost, then the title and the rest
// as far as they fit.
func (t Term) narrowSessions(ss []query.SessionRow, showAccount, tagged bool) {
	acctW, costW := 0, 0
	for _, s := range ss {
		if showAccount {
			acctW = max(acctW, width(t.accountCell(s)))
		}
		costW = max(costW, width(costText(s.Cost)))
	}
	room := max(t.Width-costW-2, 1)
	for _, s := range ss {
		head := pad(t.Ago(s.Last), len("2006-01-02"), false)
		if showAccount {
			head += "  " + pad(t.accountCell(s), acctW, false)
		}
		id := query.ShortID(s.ID)
		switch {
		case s.Live:
			id = t.paint(cLive, id+" ●")
		case s.Missing:
			id = t.dim(id + " ×")
		}
		head += "  " + id
		if tagged && s.Tag != "" {
			head += "  " + t.tag(s.Tag)
		}
		if width(head) > room {
			head = fit(stripANSI(head), room)
		}
		t.println(pad(head, room, false) + "  " + pad(t.money(costText(s.Cost)), costW, true))
		ttl := s.Title
		if ttl == "" {
			ttl = "(untitled)"
		}
		if s.AgentName != "" {
			ttl = "[" + s.AgentName + "] " + ttl
		}
		if s.Subagents > 0 {
			ttl += fmt.Sprintf(" +%d agents", s.Subagents)
		}
		if s.Leaves > 1 {
			ttl += fmt.Sprintf(" +%d branches", s.Leaves)
		}
		line := fit(ttl, max(t.Width-2, 1))
		meta := strings.Join(nonEmpty(s.Project, shortModels(s.Models), Dur(s.ActiveMS), Num(s.Tokens.InOut())+" tokens"), " · ")
		if left := t.Width - 2 - width(line) - 3; left >= 8 && meta != "" {
			line += t.dim(" · " + fit(meta, left))
		}
		t.println("  " + line)
	}
}

func nonEmpty(parts ...string) []string {
	var out []string
	for _, p := range parts {
		if p != "" && p != "-" {
			out = append(out, p)
		}
	}
	return out
}

func (t Term) accountCell(s query.SessionRow) string {
	if s.CopiedFrom == "" {
		return s.Account
	}
	return s.Account + t.dim(" ← "+s.CopiedFrom)
}

func (t Term) sessionDetails(p query.SessionPage, showAccount bool) {
	if len(p.Sessions) == 0 {
		if p.Older > 0 && !p.Filter.Since.IsZero() {
			t.printf("No sessions since %s. %d older: pass --days 0\n", p.Filter.Since.In(t.Loc).Format("2006-01-02"), p.Older)
		} else {
			t.println("No sessions match.")
		}
		t.draftsLeftOut(p.Drafts)
		return
	}
	for i, s := range p.Sessions {
		if i > 0 {
			t.println()
		}
		ttl := s.Title
		if ttl == "" {
			ttl = "(untitled)"
		}
		t.println(t.bold(fit(ttl, max(20, t.Width-len(s.ID)-2))) + "  " + t.dim(s.ID))
		where := s.Project
		if s.Cwd != "" {
			where += "  " + s.Cwd
		}
		if showAccount {
			// Plain text: the line is dimmed as a whole, and a dimmed
			// account cell inside it would end the dim early.
			acct := s.Account
			if s.CopiedFrom != "" {
				acct += " ← " + s.CopiedFrom
			}
			where = acct + "  " + where
		}
		t.println("  " + t.dim(where))
		t.printf("  %s · active %s · %d prompts · %d tool calls · %d subagents\n",
			t.Ago(s.Last), Dur(s.ActiveMS), s.Prompts, s.ToolCalls, s.Subagents)
		if len(s.Models) > 0 {
			t.println("  " + t.dim(strings.Join(s.Models, ", ")))
		}
		t.printf("  %s in · %s out · %s cache read · %s cache write · %s\n",
			Num(s.Tokens.Input), Num(s.Tokens.Output), Num(s.Tokens.CacheRead), Num(s.Tokens.CacheWrite), t.money(costText(s.Cost)))
	}
	t.println()
	more := ""
	if p.Matched > len(p.Sessions) {
		more = fmt.Sprintf(", showing %d", len(p.Sessions))
	}
	t.println(t.dim(fmt.Sprintf("%s%s · %s in · %s out · %s",
		plural(p.Matched, "session"), more, Num(p.Tokens.Input), Num(p.Tokens.Output), costText(p.Cost))))
}

func (t Term) draftsLeftOut(n int) {
	if n > 0 {
		t.println(t.dim(fmt.Sprintf("%s left out: ccli sessions --drafts lists them", plural(n, "empty Cursor IDE draft"))))
	}
}

func priceWord(ss []query.SessionRow) string {
	if len(ss) == 0 {
		return "list price"
	}
	for _, s := range ss {
		if s.Tool != account.Cursor && s.Tool != account.CursorIDE {
			return "list price"
		}
	}
	return "Cursor usage"
}

func costText(c query.Cost) string {
	s := USD(c.USD)
	if c.Unpriced > 0 {
		s += "+"
	}
	return s
}

func shortModels(ms []string) string {
	var out []string
	for _, m := range ms {
		m = strings.TrimPrefix(m, "claude-")
		if i := strings.IndexByte(m, '['); i > 0 {
			m = m[:i]
		}
		out = append(out, m)
	}
	out = dedup(out)
	if len(out) > 2 {
		return out[0] + " +" + fmt.Sprint(len(out)-1)
	}
	return strings.Join(out, ",")
}

func dedup(ss []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ShortHome writes a path under the home folder as ~/... (or ~\... on Windows).
func ShortHome(p string) string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" || h == "/" {
		return p
	}
	sep := string(os.PathSeparator)
	if p == h || strings.HasPrefix(p, h+sep) || strings.HasPrefix(p, h+"/") {
		return "~" + strings.TrimPrefix(p, h)
	}
	return p
}

// Session prints one session's detail.
func (t Term) Session(d *query.SessionDetail, all bool) {
	ttl := strings.Join(strings.Fields(d.Title), " ")
	if ttl == "" {
		ttl = "(untitled)"
	}
	t.println(t.bold(fit(ttl, max(20, t.Width))))
	state := ""
	switch {
	case d.Live:
		state = t.paint(cLive, " ● running")
	case d.Missing:
		state = t.warn(" transcript deleted, history kept")
	}
	if d.Hidden {
		state += t.dim(" · hidden from lists (ccli unhide brings it back)")
	}
	t.println(t.dim(d.ID+" · "+d.Account) + state)
	t.println()
	kv := func(k, v string) { t.printf("  %-11s %s\n", t.dim(k), v) }
	if d.Tag != "" {
		kv("tag", t.tag(d.Tag))
	}
	project := ShortHome(d.Cwd)
	if t.Verbose {
		project = d.Cwd
	}
	kv("project", project)
	switch d.GitBranch {
	case "":
	case "HEAD":
		kv("branch", "detached HEAD")
	default:
		kv("branch", d.GitBranch)
	}
	end := d.Last.In(t.Loc).Format("01-02 15:04")
	if d.Last.In(t.Loc).Year() != d.Started.In(t.Loc).Year() {
		end = d.Last.In(t.Loc).Format("2006-01-02 15:04")
	}
	kv("time", fmt.Sprintf("%s → %s  (active %s)", d.Started.In(t.Loc).Format("2006-01-02 15:04"), end, Dur(d.ActiveMS)))
	prompts := fmt.Sprintf("%d typed", d.Prompts)
	if d.OtherPrompts > 0 {
		prompts += fmt.Sprintf(", %d from tasks and other sessions", d.OtherPrompts)
	}
	kv("prompts", prompts+fmt.Sprintf(" · %d replies · %d tool calls", d.Replies, d.ToolCalls))
	kv("tokens", fmt.Sprintf("%s in · %s out · %s cache read · %s cache write", Num(d.Tokens.Input), Num(d.Tokens.Output), Num(d.Tokens.CacheRead), Num(d.Tokens.CacheWrite)))
	cost := t.money(costText(d.Cost)) + t.dim(" "+priceWord([]query.SessionRow{d.SessionRow}))
	if d.Cost.Unlogged > 0 {
		cost += t.dim(fmt.Sprintf(" (includes %s of calls Claude Code billed but did not write to the transcript)", USD(d.Cost.Unlogged)))
	}
	if d.Tool == account.Cursor && d.CopiedFrom != "" {
		cost = t.dim(fmt.Sprintf("billed in %s: this transcript is the copy a Cursor IDE agent wrote, and the IDE holds the conversation", d.CopiedFrom))
	}
	kv("cost", cost)
	if c := d.Composer; c != nil {
		if c.ContextPercent != nil {
			kv("context", fmt.Sprintf("%.0f%% of the context window in use", *c.ContextPercent))
		}
		if c.LinesAdded > 0 || c.LinesRemoved > 0 || c.FilesChanged > 0 {
			kv("changes", fmt.Sprintf("+%d -%d lines in %s", c.LinesAdded, c.LinesRemoved, plural(c.FilesChanged, "file"))+t.dim(" (Cursor's count)"))
		}
	}
	if d.Team != "" {
		kv("team", d.Team+agentSuffix(d.AgentName))
	}
	if d.Version != "" {
		kv("client", strings.TrimSpace(d.Entrypoint+" "+d.Version))
	}

	if len(d.ByModel) > 0 {
		var rows [][]string
		for _, m := range d.ByModel {
			name := m.Name
			if strings.HasPrefix(name, "adj|") || (m.Tokens.All() == 0 && m.Cost == 0) {
				continue
			}
			rows = append(rows, []string{"  " + name, fmt.Sprint(m.Sessions), Num(m.Tokens.InOut()), Num(m.Tokens.CacheRead), t.money(USD(m.Cost))})
		}
		if len(rows) > 0 {
			t.println()
			t.println(t.accent("Models"))
			if t.Verbose {
				rows = rows[:0]
				for _, m := range d.ByModel {
					name := m.Name
					if strings.HasPrefix(name, "adj|") || (m.Tokens.All() == 0 && m.Cost == 0) {
						continue
					}
					rows = append(rows, []string{"  " + name, fmt.Sprint(m.Sessions),
						Num(m.Tokens.Input), Num(m.Tokens.Output), Num(m.Tokens.CacheRead), Num(m.Tokens.CacheWrite), t.money(USD(m.Cost))})
				}
				t.table([]column{{title: "  MODEL"}, {title: "CALLS", right: true}, {title: "IN", right: true}, {title: "OUT", right: true},
					{title: "CACHE READ", right: true}, {title: "CACHE WRITE", right: true}, {title: "COST", right: true}}, rows)
			} else {
				t.table([]column{{title: "  MODEL"}, {title: "CALLS", right: true}, {title: "TOKENS", right: true}, {title: "CACHED", right: true}, {title: "COST", right: true}}, rows)
			}
		}
	}

	if len(d.Files) > 1 || len(d.Runs) > 0 {
		t.println()
		t.println(t.accent("Agents"))
		t.tree(d, all)
	}

	if d.Leaves > 1 || hasBranchLabels(d.Branches) {
		t.Branches(d, false)
	}

	if len(d.Links) > 0 {
		t.println()
		t.println(t.accent("Related sessions"))
		for _, l := range d.Links {
			label := map[string]string{
				"continues-in": "continues in", "continued-from": "continued from",
				"team-lead": "team lead", "teammate": "teammate", "copy": "copy in",
			}[l.Kind]
			extra := ""
			if l.Detail != "" && l.Kind == "teammate" {
				extra = t.dim(" [" + l.Detail + "]")
			}
			if l.Tag != "" {
				extra += " " + t.tag(l.Tag)
			}
			t.printf("  %-15s %s %s%s %s\n", t.dim(label), l.SessionID[:min(8, len(l.SessionID))], t.dim(l.Account), extra, fit(l.Title, max(20, t.Width-40)))
		}
	}

	if len(d.Moves) > 0 {
		t.println()
		t.println(t.accent("Copies between accounts"))
		for _, m := range d.Moves {
			line := fmt.Sprintf("  %s  %s %s → %s", t.dim(m.At.In(t.Loc).Format("2006-01-02 15:04")), m.Mode, m.From, m.To)
			if m.NewSessionID != "" {
				line += " as " + query.ShortID(m.NewSessionID)
			}
			t.println(line + t.dim(fmt.Sprintf("  %s in %s", humanSize(m.Bytes), plural(m.Files, "file"))))
		}
		t.println(t.dim("  what a copy brought in counts toward the account it came from; this copy counts only the work done in it"))
	}

	if len(d.Skills) > 0 || len(d.Tools) > 0 || len(d.Commands) > 0 {
		t.println()
		t.println(t.accent("Tools"))
		if len(d.Tools) > 0 {
			t.printf("  %s\n", counts(d.Tools, 8))
		}
		if len(d.Skills) > 0 {
			t.printf("  %s %s\n", t.dim("skills the model called"), counts(d.Skills, 8))
		}
		if len(d.Commands) > 0 {
			t.printf("  %s %s\n", t.dim("commands you ran"), counts(d.Commands, 8))
		}
	}

	if d.Edits != nil {
		t.edits(d, all)
	}

	t.println()
	t.println(t.accent("Turns"))
	ref := d.Account + ":" + query.ShortID(d.ID)
	t.printf("  %s\n", t.dim("ccli log "+ref+" lists every prompt with what it cost · ccli view "+ref+" browses them"))
	if d.Leaves > 1 {
		t.printf("  %s\n", t.dim("ccli tree "+ref+" shows the branch tree · --branch <id|label|#N> reads one branch"))
	}
	t.println()

	t.println(t.accent("Resume"))
	if d.Resume.Available {
		t.printf("  %s\n", d.Resume.Command)
		t.printf("  %s\n", t.dim("or: ccli resume "+ref))
	} else {
		t.printf("  %s\n", t.warn(d.Resume.Reason))
	}
}

// shownEdits is how many written files show lists without --all.
const shownEdits = 10

// edits lists the files Cursor's agents wrote, newest first.
func (t Term) edits(d *query.SessionDetail, all bool) {
	e := d.Edits
	t.println()
	t.println(t.accent("Files written"))
	head := plural(len(e.Files), "file")
	if len(e.Models) > 0 {
		head += " by " + strings.Join(e.Models, ", ")
	}
	t.printf("  %s\n", t.dim(head+", newest first, from Cursor's AI code tracking"))
	n := len(e.Files)
	if !all {
		n = min(n, shownEdits)
	}
	for _, f := range e.Files[:n] {
		p := f.Path
		if !t.Verbose {
			p = underProject(p, d.Cwd)
		}
		line := "  " + t.dim(f.Last.In(t.Loc).Format("01-02 15:04")) + "  " + fitEnd(p, max(20, t.Width-16))
		if len(e.Models) > 1 {
			line += t.dim("  " + strings.Join(f.Models, ", "))
		}
		t.println(line)
	}
	if n < len(e.Files) {
		t.printf("  %s\n", t.dim(fmt.Sprintf("+%d more: ccli show %s:%s --all lists every one", len(e.Files)-n, d.Account, query.ShortID(d.ID))))
	}
}

// underProject writes a path inside the session's folder relative to it,
// and any other under the home folder as ~/...
func underProject(p, cwd string) string {
	if cwd != "" && cwd != "/" && strings.HasPrefix(p, strings.TrimSuffix(cwd, "/")+"/") {
		return strings.TrimPrefix(p, strings.TrimSuffix(cwd, "/")+"/")
	}
	return ShortHome(p)
}

func agentSuffix(name string) string {
	if name == "" {
		return ""
	}
	return " as " + name
}

func counts(cs []query.Count, n int) string {
	var parts []string
	for i, c := range cs {
		if i == n {
			parts = append(parts, fmt.Sprintf("+%d more", len(cs)-n))
			break
		}
		parts = append(parts, fmt.Sprintf("%s %d", c.Name, c.N))
	}
	return strings.Join(parts, " · ")
}

// tree prints the main transcript, subagents nested by who spawned them, and
// workflow runs, with a line that adds the parts up to the session's cost.
func (t Term) tree(d *query.SessionDetail, all bool) {
	children := map[string][]query.FileInfo{} // parent agent id ("" = main) -> subagents
	known := map[string]bool{}
	var main *query.FileInfo
	var subCost float64
	subs := 0
	for i := range d.Files {
		f := d.Files[i]
		switch f.Kind {
		case "main":
			main = &d.Files[i]
		case "subagent":
			known[f.AgentID] = true
			subs++
			subCost += f.Cost
		}
	}
	for _, f := range d.Files {
		if f.Kind != "subagent" {
			continue
		}
		parent := f.Parent
		if !known[parent] {
			parent = "" // its parent's transcript is gone: show it at the top
		}
		children[parent] = append(children[parent], f)
	}
	var runCost float64
	for _, r := range d.Runs {
		runCost += r.Cost
	}
	parts := []string{}
	if main != nil {
		parts = append(parts, "main "+USD(main.Cost))
	}
	if subs > 0 {
		parts = append(parts, fmt.Sprintf("%s %s", plural(subs, "subagent"), USD(subCost)))
	}
	if len(d.Runs) > 0 {
		parts = append(parts, fmt.Sprintf("%s %s", plural(len(d.Runs), "workflow run"), USD(runCost)))
	}
	if d.Cost.Unlogged > 0 {
		parts = append(parts, "unlogged "+USD(d.Cost.Unlogged))
	}
	t.printf("  %s\n", t.dim(strings.Join(parts, " · ")))

	limit, shown, hidden := 30, 0, 0
	if all {
		limit = 1 << 30
	}
	var walk func(parent, indent string, depth int)
	walk = func(parent, indent string, depth int) {
		kids := children[parent]
		sort.Slice(kids, func(i, j int) bool { return kids[i].Started.Before(kids[j].Started) })
		for i, k := range kids {
			if shown >= limit {
				hidden++
				walk(k.AgentID, indent, depth+1)
				continue
			}
			shown++
			branch, next := "├─ ", "│  "
			if i == len(kids)-1 {
				branch, next = "└─ ", "   "
			}
			extra := ""
			if k.Shape == "background" {
				extra += " bg"
			}
			if k.Turn > 0 {
				extra += fmt.Sprintf(" · turn %d", k.Turn)
			}
			extra += fmt.Sprintf(" · %s tokens · %s", Num(k.Tokens.InOut()), USD(k.Cost))
			if k.Missing {
				extra += " ×"
			}
			label := fit(shortPaths(query.AgentLabel(k)), max(24, t.Width-len(indent)-width(extra)-6))
			t.printf("%s%s%s%s\n", indent, t.dim(branch), label, t.dim(extra))
			if depth < 16 {
				walk(k.AgentID, indent+t.dim(next), depth+1)
			}
		}
	}
	walk("", "  ", 0)
	if hidden > 0 {
		t.printf("  %s\n", t.dim(fmt.Sprintf("… %d more agents (ccli show --all %s:%s)", hidden, d.Account, query.ShortID(d.ID))))
	}
	shownRuns := 0
	for _, r := range d.Runs {
		if shownRuns >= limit {
			break
		}
		shownRuns++
		when := ""
		if !r.At.IsZero() {
			when = r.At.In(t.Loc).Format("01-02 15:04") + " "
		}
		turn := ""
		if r.Turn > 0 {
			turn = fmt.Sprintf(" · turn %d", r.Turn)
		}
		t.printf("  %s%s\n", t.dim(when), runLine(t, r)+t.dim(turn))
	}
	if len(d.Runs) > shownRuns {
		t.printf("  %s\n", t.dim(fmt.Sprintf("… %d more workflow runs (ccli show --all %s:%s)", len(d.Runs)-shownRuns, d.Account, query.ShortID(d.ID))))
	}
}

// Overview prints the dashboard.
func (t Term) Overview(o *query.Overview, days int) {
	span := "all time"
	if days > 0 {
		span = fmt.Sprintf("last %d days", days)
	}
	accts := "all accounts"
	if len(o.Filter.Accounts) > 0 {
		accts = strings.Join(o.Filter.Accounts, ", ")
	}
	t.println(t.bold("Usage") + t.dim(" · "+accts+" · "+span))
	t.println()
	tiles := [][2]string{
		{"SESSIONS", fmt.Sprintf("%d", o.Sessions)},
		{"TOKENS", Num(o.Tokens.InOut())},
		{"COST", costText(o.Cost)},
		{"CACHE READ", Num(o.Tokens.CacheRead)},
		{"ACTIVE", Dur(o.ActiveMS)},
		{"PROJECTS", fmt.Sprintf("%d", o.Projects)},
	}
	subs := []string{
		fmt.Sprintf("median %s · p90 %s", Num(o.MedianTokens), Num(o.P90Tokens)),
		fmt.Sprintf("in %s · out %s", Num(o.Tokens.Input), Num(o.Tokens.Output)),
		"list price",
		fmt.Sprintf("hit rate %.0f%%", o.CacheHitRate*100),
		fmt.Sprintf("on %d days", o.ActiveDays),
		"",
	}
	t.tiles(tiles, subs)
	if o.Cost.Unlogged > 0 {
		t.println(t.dim(fmt.Sprintf("Cost includes %s that Claude Code billed for calls it does not write to transcripts.", USD(o.Cost.Unlogged))))
	}
	t.println()
	t.daily(o.Daily)
	if t.Verbose {
		for _, d := range o.Daily {
			if d.Tokens.All() == 0 && d.Cost == 0 {
				continue
			}
			t.printf("  %s  %s in · %s out · %s cache read · %s\n",
				d.Date, Num(d.Tokens.Input), Num(d.Tokens.Output), Num(d.Tokens.CacheRead), USD(d.Cost))
		}
	}
	t.println()
	half := (t.Width - 4) / 2
	if half < 34 {
		t.shares("Projects", o.ByProject, t.Width-2)
		t.println()
		t.shares("Models", o.ByModel, t.Width-2)
	} else {
		left := t.sharesLines("Projects", o.ByProject, half)
		right := t.sharesLines("Models", o.ByModel, half)
		t.sideBySide(left, right, half)
	}
	if len(o.ByAccount) > 1 {
		t.println()
		t.shares("Accounts", o.ByAccount, min(t.Width-2, 90))
	}
	t.println()
	t.heatmap(o.Heatmap)
	t.println()
	t.shape(o.Shape)
	if len(o.Skills) > 0 {
		t.println()
		t.println(t.accent("Skills"))
		top := o.Skills
		if !t.Verbose && len(top) > 8 {
			top = top[:8]
		}
		maxUses := top[0].Uses
		for _, s := range top {
			t.printf("  %s %s %s\n", pad(fit(s.Name, 26), 26, false), pad(t.accent(bar(float64(s.Uses)/float64(maxUses), 20)), 20, false),
				t.dim(plural(s.Uses, "use")+" · "+plural(s.Sessions, "session")))
		}
	}
}

func (t Term) tiles(tiles [][2]string, subs []string) {
	per := len(tiles)
	cell := (t.Width - 2) / per
	if cell < 24 {
		per = 3
		cell = (t.Width - 2) / per
	}
	for start := 0; start < len(tiles); start += per {
		end := min(start+per, len(tiles))
		var l1, l2, l3 strings.Builder
		for i := start; i < end; i++ {
			l1.WriteString(pad("  "+t.dim(tiles[i][0]), cell, false))
			val := tiles[i][1]
			if tiles[i][0] == "COST" {
				val = t.money(val)
			}
			l2.WriteString(pad("  "+t.bold(val), cell, false))
			l3.WriteString(pad("  "+t.dim(fit(subs[i], cell-3)), cell, false))
		}
		t.println(strings.TrimRight(l1.String(), " "))
		t.println(strings.TrimRight(l2.String(), " "))
		t.println(strings.TrimRight(l3.String(), " "))
	}
}

// daily draws a column chart of tokens (in+out) per day, 6 rows tall.
func (t Term) daily(days []query.Day) {
	if len(days) == 0 {
		return
	}
	t.println(t.accent("By day") + t.dim("  tokens in+out, with cost"))
	avail := t.Width - 10
	vals := make([]float64, len(days))
	for i, d := range days {
		vals[i] = float64(d.Tokens.InOut())
	}
	// Group days into columns when there are more days than room.
	group := 1
	for len(days)/group > avail {
		group++
	}
	var cols []float64
	var labels []string
	for i := 0; i < len(days); i += group {
		sum := 0.0
		for j := i; j < min(i+group, len(days)); j++ {
			sum += vals[j]
		}
		cols = append(cols, sum)
		labels = append(labels, days[i].Date)
	}
	maxV := 0.0
	for _, v := range cols {
		if v > maxV {
			maxV = v
		}
	}
	colW := 1
	if len(cols)*2 <= avail {
		colW = 2
	}
	if len(cols)*3 <= avail {
		colW = 3
	}
	const height = 6
	levels := []rune(" ▁▂▃▄▅▆▇█")
	for row := height; row >= 1; row-- {
		var b strings.Builder
		if row == height {
			b.WriteString(pad(Num(int64(maxV)), 7, true) + " ")
		} else {
			b.WriteString(strings.Repeat(" ", 8))
		}
		for _, v := range cols {
			h := 0.0
			if maxV > 0 {
				h = v / maxV * height
			}
			var r rune
			switch {
			case h >= float64(row):
				r = '█'
			case h > float64(row-1):
				r = levels[int((h-float64(row-1))*8)]
			default:
				r = ' '
			}
			cell := strings.Repeat(string(r), colW-1)
			if colW == 1 {
				cell = string(r)
			} else {
				cell += " "
			}
			b.WriteString(t.accent(cell))
		}
		t.println(strings.TrimRight(b.String(), " "))
	}
	// Date axis: first, middle and last.
	axis := []rune(strings.Repeat(" ", 8+len(cols)*colW))
	put := func(i int, s string) {
		pos := 8 + i*colW
		for k, r := range s {
			if pos+k < len(axis) {
				axis[pos+k] = r
			}
		}
	}
	short := func(d string) string { return d[5:] }
	put(0, short(labels[0]))
	if len(labels) > 12 {
		put(len(labels)/2-2, short(labels[len(labels)/2]))
	}
	last := short(labels[len(labels)-1])
	put(max(0, len(labels)-len(last)/colW-1), last)
	t.println(t.dim(strings.TrimRight(string(axis), " ")))
	var cost float64
	peak := query.Day{}
	for _, d := range days {
		cost += d.Cost
		if d.Tokens.InOut() > peak.Tokens.InOut() {
			peak = d
		}
	}
	if peak.Date != "" {
		t.println(t.dim(fmt.Sprintf("        busiest %s: %s tokens, %s", peak.Date, Num(peak.Tokens.InOut()), USD(peak.Cost))))
	}
}

func (t Term) sharesLines(title string, ss []query.Share, w int) []string {
	out := []string{t.accent(title)}
	if len(ss) == 0 {
		return append(out, t.dim("  none"))
	}
	top := ss
	if len(top) > 6 {
		top = top[:6]
	}
	maxC := top[0].Cost
	if maxC == 0 {
		maxC = 1
	}
	nameW := min(18, w/3)
	barW := w - nameW - 20
	if barW < 4 {
		barW = 4
	}
	for _, s := range top {
		name := strings.TrimPrefix(s.Name, "claude-")
		out = append(out, fmt.Sprintf("  %s %s %s %s",
			pad(fit(name, nameW), nameW, false),
			pad(t.accent(bar(s.Cost/maxC, barW)), barW, false),
			pad(Num(s.Tokens.InOut()), 6, true),
			pad(t.money(USD(s.Cost)), 8, true)))
	}
	if len(ss) > len(top) {
		out = append(out, t.dim(fmt.Sprintf("  +%d more", len(ss)-len(top))))
	}
	return out
}

func (t Term) shares(title string, ss []query.Share, w int) {
	for _, l := range t.sharesLines(title, ss, w) {
		t.println(l)
	}
}

func (t Term) sideBySide(left, right []string, w int) {
	n := max(len(left), len(right))
	for i := 0; i < n; i++ {
		l, r := "", ""
		if i < len(left) {
			l = left[i]
		}
		if i < len(right) {
			r = right[i]
		}
		t.println(strings.TrimRight(pad(l, w+2, false)+r, " "))
	}
}

// heatmap prints active time by weekday and hour.
func (t Term) heatmap(h [7][24]int64) {
	var maxV int64
	for _, row := range h {
		for _, v := range row {
			if v > maxV {
				maxV = v
			}
		}
	}
	t.println(t.accent("When you work") + t.dim("  active time by weekday and hour, "+zoneName(t)))
	cellW := 2
	if t.Width < 60 {
		cellW = 1
	}
	shades := []string{"·", "░", "▒", "▓", "█"}
	names := []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
	for d, row := range h {
		var b strings.Builder
		b.WriteString("  " + t.dim(names[d]) + " ")
		for _, v := range row {
			i := 0
			if maxV > 0 && v > 0 {
				i = 1 + int(float64(v)/float64(maxV)*3.999)
			}
			cell := strings.Repeat(shades[i], cellW)
			if i == 0 {
				cell = t.dim(cell)
			} else {
				cell = t.accent(cell)
			}
			b.WriteString(cell)
		}
		t.println(b.String())
	}
	axis := "      "
	for hr := 0; hr < 24; hr += 6 {
		axis += pad(fmt.Sprint(hr), 6*cellW, false)
	}
	t.println(t.dim(strings.TrimRight(axis, " ")))
	if maxV > 0 {
		bd, bh := 0, 0
		for d := range h {
			for hr := range h[d] {
				if h[d][hr] > h[bd][bh] {
					bd, bh = d, hr
				}
			}
		}
		t.println(t.dim(fmt.Sprintf("  busiest hour: %s %02d:00", names[bd], bh)))
	}
}

func (t Term) shape(s query.Shape) {
	t.println(t.accent("Session shape"))
	row := func(name string, bs []query.Bucket) {
		total := 0
		for _, b := range bs {
			total += b.Count
		}
		var parts []string
		for _, b := range bs {
			parts = append(parts, fmt.Sprintf("%s %s", t.dim(b.Label), pctBar(t, b.Count, total)))
		}
		t.printf("  %s %s\n", pad(t.dim(name), 20, false), strings.Join(parts, "  "))
	}
	row("prompts", s.Prompts)
	row("active minutes", s.ActiveMinutes)
	row("tool calls/prompt", s.ToolsPerPrompt)
}

func pctBar(t Term, n, total int) string {
	if total == 0 || n == 0 {
		return t.dim("0")
	}
	return t.accent(fmt.Sprint(n))
}

// Since returns a short "since" description for a range start.
func Since(t time.Time) string {
	if t.IsZero() {
		return "all time"
	}
	return "since " + t.Format("2006-01-02")
}

func zoneName(t Term) string {
	name, off := t.Now.In(t.Loc).Zone()
	return fmt.Sprintf("%s (UTC%+d)", name, off/3600)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// Plural writes a count with its noun: "1 agent", "3 agents".
func Plural(n int, word string) string { return plural(n, word) }
