package tui

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/render"
)

// sessionsScreen lists sessions grouped by project, under a title row in
// the project's color. The project used last comes first, and the newest
// session first within it; the preview is `ccli show`. Later reads of the
// list run off the update loop (reloadSessions).
func (v *viewer) sessionsScreen() (*screen, error) {
	s := newScreen("sessions", sessionsRole)
	page, err := v.src.Sessions(v.ctx, v.sessionFilter(v.showHidden))
	if err != nil {
		return nil, err
	}
	v.setSessions(s, page, v.showHidden)
	return s, nil
}

// scopeText names what the session list is narrowed to, for its title:
// " in talcum", " in ~/code/app" and " (codex)", or nothing.
func (v *viewer) scopeText() string {
	s := ""
	if len(v.scope.Accounts) > 0 {
		s = " in " + strings.Join(v.scope.Accounts, ", ")
	}
	if len(v.scope.Dirs) > 0 {
		s = " in " + render.ShortHome(v.scope.Dirs[0])
	}
	if len(v.scope.Tools) > 0 {
		var ts []string
		for _, t := range v.scope.Tools {
			ts = append(ts, string(t))
		}
		s += " (" + strings.Join(ts, ", ") + ")"
	}
	return s
}

// sessionFilter selects the hidden sessions, or the others.
func (v *viewer) sessionFilter(hidden bool) query.Filter {
	f := query.Filter{Loc: v.loc, Sort: "last", Dirs: v.scope.Dirs, Tools: v.scope.Tools, Accounts: v.scope.Accounts}
	if hidden {
		f.Show = query.HiddenOnly
	}
	return f
}

// setSessions lists a page of sessions on s, the hidden ones or the others,
// and sets the screen's title and hint to match.
func (v *viewer) setSessions(s *screen, page query.SessionPage, hidden bool) {
	groups := groupByProject(page.Sessions)
	cols := measureSessions(page.Sessions)
	var items []item
	for _, g := range groups {
		items = append(items, projectHeader(g))
		for _, row := range g.rows {
			items = append(items, v.sessionItem(row, cols))
		}
	}
	v.replace(s, items)
	projects := render.Plural(len(groups), "project")
	if hidden {
		s.title = "hidden sessions" + v.scopeText()
		s.hint = render.Plural(len(page.Sessions), "hidden session") + " · " + projects
		return
	}
	s.title = "sessions" + v.scopeText()
	s.hint = render.Plural(len(page.Sessions), "session") + " · " + projects
	if page.Hidden > 0 {
		s.hint += fmt.Sprintf(" · %d hidden", page.Hidden)
	}
}

type projectGroup struct {
	key  string // the folder, or the project key without one
	name string
	rows []query.SessionRow
	usd  float64
}

// groupByProject keeps the order rows arrive in: a project is placed where
// its first session is. Sessions group by folder, so two folders with the
// same base name stay apart.
func groupByProject(rows []query.SessionRow) []*projectGroup {
	var groups []*projectGroup
	byKey := map[string]*projectGroup{}
	for _, row := range rows {
		key := row.Cwd
		if key == "" {
			key = row.ProjectKey
		}
		g := byKey[key]
		if g == nil {
			name := row.Project
			if name == "" {
				name = "(no folder)"
			}
			g = &projectGroup{key: key, name: name}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.rows = append(g.rows, row)
		g.usd += row.Cost.USD
	}
	return groups
}

// projectColors are one cool family around the accent blue, from sea
// green through blue to lavender, all mid-light so they read on dark and
// light backgrounds alike.
var projectColors = []string{"72", "73", "74", "67", "68", "110", "104", "140"}

// projectColor picks a color from the project's name, so a project keeps
// its color from one run to the next.
func projectColor(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	return projectColors[h.Sum32()%uint32(len(projectColors))]
}

func projectHeader(g *projectGroup) item {
	return item{
		header: true,
		id:     "project:" + g.key,
		row: func(w int) string {
			n := "1 session"
			if len(g.rows) != 1 {
				n = fmt.Sprintf("%d sessions", len(g.rows))
			}
			text := " " + paint("1;38;5;"+projectColor(g.name), g.name) + dim("  "+n+" · "+render.USD(g.usd)+" ")
			return text + dim(strings.Repeat("─", max(0, w-ansi.StringWidth(text))))
		},
	}
}

// maxTagCells is the widest the tag column gets in the list; a longer tag
// is cut short there and shown whole in the preview.
const maxTagCells = 12

// The tag column gives way to the title: it shrinks so the title keeps at
// least minTitleCells, and is left out when fewer than minTagCells remain.
const (
	minTitleCells = 16
	minTagCells   = 4
)

// rowPrefixCells is the width of the when, cost and live columns with the
// spaces after them.
const rowPrefixCells = 10 + 1 + 8 + 1 + 1 + 1

// tagCells is how wide the tag column is in a row w cells wide.
func (c sessionCols) tagCells(w int) int {
	room := w - rowPrefixCells - c.account - 1 - 1 - minTitleCells
	if n := min(c.tag, room); n >= minTagCells {
		return n
	}
	return 0
}

// sessionCols are the widths of the padded columns in session rows, so
// tags and titles line up down the list.
type sessionCols struct{ account, tag int }

// measureSessions sizes the columns to the widest value on the page. The
// tag column is left out (width 0) when no session has a tag.
func measureSessions(rows []query.SessionRow) sessionCols {
	var c sessionCols
	for _, row := range rows {
		c.account = max(c.account, ansi.StringWidth(row.Account))
		c.tag = max(c.tag, min(maxTagCells, ansi.StringWidth(row.Tag)))
	}
	return c
}

// padCells pads s with spaces to w cells, cutting it short when wider.
func padCells(s string, w int) string {
	s = ansi.Truncate(s, w, "…")
	return s + strings.Repeat(" ", max(0, w-ansi.StringWidth(s)))
}

func (v *viewer) sessionItem(row query.SessionRow, cols sessionCols) item {
	ref := row.Account + ":" + row.ID
	title := row.Title
	if title == "" {
		title = "(untitled)"
	}
	return item{
		row: func(w int) string {
			when := fmt.Sprintf("%-10s", v.term(0).Ago(row.Last))
			cost := fmt.Sprintf("%8s", render.USD(row.Cost.USD))
			live := " "
			if row.Live {
				live = paint("38;5;203", "●")
			}
			line := dim(when) + " " + money(cost) + " " + live + " " + dim(padCells(row.Account, cols.account)) + " "
			if n := cols.tagCells(w); n > 0 {
				line += tagged(padCells(row.Tag, n)) + " "
			}
			ttl := title
			if row.Leaves > 1 {
				badge := accent(fmt.Sprintf(" · %db", row.Leaves))
				room := w - ansi.StringWidth(line) - ansi.StringWidth(badge)
				if room >= 6 {
					return line + ansi.Truncate(ttl, room, "…") + badge
				}
			}
			return line + ttl
		},
		search:   strings.ToLower(title + " " + row.Tag + " " + row.ID + " " + row.Cwd + " " + row.Account),
		id:       ref,
		tag:      row.Tag,
		branches: row.Leaves > 1,
		load: func() (any, error) {
			d, err := v.src.Session(v.ctx, ref)
			if err != nil {
				return nil, err // never a nil *SessionDetail inside a non-nil any
			}
			return d, nil
		},
		draw: func(v *viewer, data any, w int) string {
			return v.capture(w, func(t render.Term) { t.Session(data.(*query.SessionDetail), false) })
		},
		open: func(any) *screen {
			s, err := v.initialSessionScreen(ref, "")
			if err != nil {
				v.status = err.Error()
				return nil
			}
			return s
		},
	}
}

// turnsScreenBranch lists turns of a session (or of a specific Pi branch when
// branchRef is non-empty).
func (v *viewer) turnsScreenBranch(ref, branchRef string) (*screen, error) {
	return v.turnsScreenBranchAt(ref, branchRef, nil, 0)
}

// turnsScreenBranchAt lists the complete turns along one branch (root through
// branchRef). When det is non-nil (or loaded for a multi-branch Pi session),
// chronological order marks each ancestor segment boundary with a clean header.
// focusSeq > 0 starts the cursor on that turn; 0 starts on the latest turn.
func (v *viewer) turnsScreenBranchAt(ref, branchRef string, det *query.SessionDetail, focusSeq int) (*screen, error) {
	var l *query.TurnList
	var err error
	if branchRef == "" {
		l, err = v.src.Turns(v.ctx, ref)
	} else {
		l, err = v.src.BranchTurns(v.ctx, ref, branchRef)
	}
	if err != nil {
		return nil, err
	}
	if l.BranchID != "" && det == nil {
		// Segment headers are cosmetic; if detail fails to load, the list stays flat.
		det, _ = v.src.Session(v.ctx, ref)
	}
	title := l.Session.Title
	if title == "" {
		title = query.ShortID(l.Session.ID)
	}
	btag := ""
	if l.BranchID != "" {
		btag = query.ShortID(l.BranchID)
		if l.BranchLabel != "" {
			btag = l.BranchLabel
		}
		title += " [" + btag + "]"
	}
	s := newScreen(title, turnsRole)
	s.sessionRef = ref
	s.branchID = l.BranchID
	s.branchTag = btag
	s.hasBranches = l.Session.Leaves > 1
	s.branchDetail = det
	s.rebuild = func(v *viewer) ([]item, error) { return v.turnItemsBranch(ref, branchRef, l, det), nil }
	s.list.set(v.turnItemsBranch(ref, branchRef, l, det))
	if l.BranchID != "" {
		var branchCost float64
		for _, tr := range l.Turns {
			branchCost += tr.Total()
		}
		if branchCost > 0 {
			s.hint = fmt.Sprintf("%d typed on branch · %s native", l.Human(), render.USD(branchCost))
		} else {
			s.hint = fmt.Sprintf("%d typed on branch", l.Human())
		}
	} else {
		s.hint = fmt.Sprintf("%d typed · %s", l.Human(), render.USD(l.Session.Cost.USD))
	}
	if l.Session.Leaves > 1 {
		s.hint += fmt.Sprintf(" · %d branches (b)", l.Session.Leaves)
	}
	selected := false
	if focusSeq > 0 {
		for i, it := range s.list.all {
			if it.turnSeq == focusSeq {
				s.list.selectIndex(i)
				selected = true
				break
			}
		}
	}
	// Default to the latest turn: that is usually the one being looked for.
	if !selected && len(s.list.shown) > 0 && !v.sortCost {
		s.list.bottom()
	}
	return s, nil
}

func (v *viewer) turnItemsBranch(ref, branchRef string, l *query.TurnList, det *query.SessionDetail) []item {
	makeItem := func(tr query.TurnRow) item {
		return item{
			row: func(w int) string {
				cost := ""
				if c := tr.Total(); c > 0 {
					cost = render.USD(c)
				}
				head := tr.Headline
				if head == "" && tr.Images > 0 {
					head = "(image)"
				}
				if tag := map[string]string{"task": "task ", "peer": "peer ", "other": "system ", "start": "start "}[tr.Kind]; tag != "" {
					head = tag + head
				}
				return fmt.Sprintf("%4d ", tr.Seq) + dim(tr.At.In(v.loc).Format("01-02 15:04")) + " " + money(fmt.Sprintf("%7s", cost)) + " " + head
			},
			search:  strings.ToLower(tr.Prompt),
			id:      fmt.Sprint(tr.Seq),
			turnSeq: tr.Seq,
			dim:     tr.Kind != "human",
			load: func() (any, error) {
				var ds []*query.TurnDetail
				var err error
				if branchRef == "" {
					ds, err = v.src.TurnRange(v.ctx, ref, tr.Seq, tr.Seq, true)
				} else {
					ds, err = v.src.BranchTurnRange(v.ctx, ref, branchRef, tr.Seq, tr.Seq, true)
				}
				if len(ds) == 0 {
					return nil, err
				}
				if err != nil && ds[0].Turn == nil {
					return ds[0], err
				}
				return ds[0], nil
			},
			transcript: true,
			draw: func(v *viewer, data any, w int) string {
				if v.tools {
					return v.toolPane(data, w)
				}
				return v.capture(w, func(t render.Term) { t.Turn(data.(*query.TurnDetail), v.opt) })
			},
			children: func(data any) *screen {
				d, ok := data.(*query.TurnDetail)
				if !ok || len(d.Agents) == 0 && len(d.Runs) == 0 {
					return nil
				}
				return v.agentsScreen(ref, fmt.Sprintf("turn %d agents", tr.Seq), d.Agents, d.Runs)
			},
			copy: func(data any) string {
				_, rest := conv.SplitReminders(tr.Prompt)
				if d, ok := data.(*query.TurnDetail); ok && d.Turn != nil {
					if p := d.Turn.Prompt(); p != nil {
						_, rest = conv.SplitReminders(p.Text)
					}
				}
				return conv.PromptDisplay(rest)
			},
		}
	}

	// When viewing one complete branch in chronological order, mark each
	// segment along its lineage with a subtle section header (matching
	// projectHeader in sessionsScreen). Cost-sorted mode stays flat.
	if !v.sortCost && l.BranchID != "" && det != nil {
		chain := branchLineage(det.Branches, l.BranchID)
		if len(chain) > 1 {
			segEnd := make([]int, len(chain))
			sum := 0
			for i, b := range chain {
				sum += b.Prompts
				segEnd[i] = sum
			}
			buckets := make([][]query.TurnRow, len(chain))
			h := 0
			for _, tr := range l.Turns {
				if tr.Kind == "human" {
					h++
				}
				if !v.allTurns && tr.Kind != "human" {
					continue
				}
				si := len(chain) - 1
				if h == 0 {
					si = 0
				} else {
					for i, end := range segEnd {
						if h <= end {
							si = i
							break
						}
					}
				}
				buckets[si] = append(buckets[si], tr)
			}
			var items []item
			for i, b := range chain {
				if len(buckets[i]) == 0 {
					continue
				}
				items = append(items, branchTurnHeader(b, len(buckets[i])))
				for _, tr := range buckets[i] {
					items = append(items, makeItem(tr))
				}
			}
			return items
		}
	}

	turns := make([]query.TurnRow, 0, len(l.Turns))
	for _, t := range l.Turns {
		if v.allTurns || t.Kind == "human" {
			turns = append(turns, t)
		}
	}
	if v.sortCost {
		sort.SliceStable(turns, func(i, j int) bool { return turns[i].Total() > turns[j].Total() })
	}
	items := make([]item, 0, len(turns))
	for _, tr := range turns {
		items = append(items, makeItem(tr))
	}
	return items
}

// agentsScreen lists subagents (as a tree) and workflow runs.
func (v *viewer) agentsScreen(ref, title string, nodes []query.AgentNode, runs []query.RunInfo) *screen {
	s := newScreen(title, agentsRole)
	var items []item
	var walk func(ns []query.AgentNode, prefix string)
	walk = func(ns []query.AgentNode, prefix string) {
		for i, n := range ns {
			n := n
			branch, next := "├ ", "│ "
			if i == len(ns)-1 {
				branch, next = "└ ", "  "
			}
			p := prefix + branch
			items = append(items, v.agentItem(ref, n, p))
			walk(n.Children, prefix+next)
		}
	}
	walk(nodes, "")
	for _, r := range runs {
		r := r
		name := r.Name
		if name == "" {
			name = r.ID
		}
		items = append(items, item{
			row: func(w int) string {
				return "workflow " + name + " " + dim(fmt.Sprintf("%d agents · %s", max(r.Started, r.Agents), render.USD(r.Cost)))
			},
			search: strings.ToLower("workflow " + name + " " + r.ID + " " + r.Summary),
			load: func() (any, error) {
				info, nodes, status, err := v.src.RunAgents(v.ctx, ref, r.ID)
				if err != nil {
					return nil, err
				}
				return runData{info, nodes, status}, nil
			},
			draw: func(v *viewer, data any, w int) string {
				d := data.(runData)
				return v.capture(w, func(t render.Term) { t.RunAgents(d.info, d.nodes, d.status, ref) })
			},
			open: func(data any) *screen {
				d := data.(runData)
				rs := newScreen(name, runRole)
				var its []item
				pw := 0
				for _, n := range d.nodes {
					pw = max(pw, len([]rune(n.Phase)))
				}
				for _, n := range d.nodes {
					it := v.agentItem(ref, n, "")
					st := d.status[n.AgentID]
					inner := it.row
					it.row = func(w int) string {
						mark := dim(fmt.Sprintf("%-10s", st))
						if st == "failed" {
							mark = warn(fmt.Sprintf("%-10s", st))
						}
						return mark + " " + dim(fmt.Sprintf("%-*s ", pw, n.Phase)) + inner(w-12-pw)
					}
					its = append(its, it)
				}
				rs.list.set(its)
				rs.hint = fmt.Sprintf("%d agents", len(its))
				return rs
			},
		})
	}
	s.list.set(items)
	var parts []string
	if n := len(items) - len(runs); n > 0 {
		parts = append(parts, render.Plural(n, "agent"))
	}
	if len(runs) > 0 {
		parts = append(parts, render.Plural(len(runs), "workflow run"))
	}
	s.hint = strings.Join(parts, ", ")
	return s
}

type runData struct {
	info   *query.RunInfo
	nodes  []query.AgentNode
	status map[string]string
}

func (v *viewer) agentItem(ref string, n query.AgentNode, prefix string) item {
	return item{
		row: func(w int) string {
			return dim(prefix) + n.Label + " " + dim(render.USD(n.Cost))
		},
		search: strings.ToLower(n.Label + " " + n.AgentID),
		load: func() (any, error) {
			// A log can come back with an error (its transcript is gone);
			// keep it then, but never a nil *AgentLog inside a non-nil any.
			a, err := v.src.Agent(v.ctx, ref, n.AgentID)
			if a == nil {
				return nil, err
			}
			return a, err
		},
		transcript: true,
		draw: func(v *viewer, data any, w int) string {
			return v.capture(w, func(t render.Term) { t.AgentLog(data.(*query.AgentLog), v.opt) })
		},
		children: func(data any) *screen {
			a, ok := data.(*query.AgentLog)
			if !ok || len(a.Agent.Children) == 0 {
				return nil
			}
			return v.agentsScreen(ref, "agents of "+query.ShortID(n.AgentID), a.Agent.Children, nil)
		},
		copy: func(data any) string {
			a, ok := data.(*query.AgentLog)
			if !ok {
				return ""
			}
			for _, t := range a.Turns {
				if p := t.Prompt(); p != nil {
					return p.Text
				}
			}
			return ""
		},
	}
}
