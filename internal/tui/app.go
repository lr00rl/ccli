// Package tui is ccli's interactive browser: sessions, then a session's
// turns, then the agents a turn started, each with a live preview rendered
// by the same code as `ccli show` and `ccli log`.
package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/render"
)

// Source is what the browser reads; *query.DB implements it.
type Source interface {
	Sessions(ctx context.Context, f query.Filter) (query.SessionPage, error)
	Session(ctx context.Context, ref string) (*query.SessionDetail, error)
	Turns(ctx context.Context, ref string) (*query.TurnList, error)
	TurnRange(ctx context.Context, ref string, from, to int, all bool) ([]*query.TurnDetail, error)
	BranchTurns(ctx context.Context, ref, branchRef string) (*query.TurnList, error)
	BranchTurnRange(ctx context.Context, ref, branchRef string, from, to int, all bool) ([]*query.TurnDetail, error)
	Agent(ctx context.Context, ref, agentID string) (*query.AgentLog, error)
	RunAgents(ctx context.Context, ref, runID string) (*query.RunInfo, []query.AgentNode, map[string]string, error)
	Hide(ctx context.Context, refs []string, now time.Time) ([]query.HideResult, error)
	Unhide(ctx context.Context, refs []string) ([]query.HideResult, error)
	Tag(ctx context.Context, ref, tag string, now time.Time) (query.TagResult, error)
}

// role is what a screen lists; its keys and footer follow from it.
type role int

const (
	sessionsRole role = iota
	turnsRole
	branchesRole
	agentsRole
	runRole // a workflow run's agents
)

// screen is one level of the browser.
type screen struct {
	title            string
	role             role
	hint             string
	sessionRef       string // non-empty on turnsRole and branchesRole screens
	branchID         string // resolved Pi branch EndID on turnsRole, when viewing one branch
	branchTag        string // label or short id for header breadcrumb when viewing one branch
	hasBranches      bool   // true on turnsRole when the session has >1 Pi branch
	branchDetail     *query.SessionDetail
	branchMode       branchViewMode
	branchExpanded   map[string]bool            // EndID -> expanded inline in branchesRole
	branchTurns      map[string][]query.TurnRow // EndID -> turns strictly in that segment
	branchLeafRef    map[string]string          // EndID -> descendant leaf EndID for cached BranchTurns
	branchAncPrompts map[string]int             // EndID -> cumulative prompts of strict ancestors
	branchHasKids    map[string]bool            // EndID -> whether segment has child branches
	list             list
	data             map[int]any
	errs             map[int]error
	// inflight is the item a preview load is running for, -1 for none. One
	// load runs at a time: the store has one connection, so loads for rows
	// the cursor has already left would queue ahead of everything else.
	inflight int
	vp       viewport.Model
	shown    string // cache key of what the preview holds
	focus    bool   // the preview has the keyboard
	full     bool   // narrow terminals: the preview fills the screen
	// rebuild lists the items again, after a sort or a toggle, from what is
	// already loaded. Nil for screens that never change this way.
	rebuild func(v *viewer) ([]item, error)
	// gen changes whenever the items are rebuilt, so the index a load or a
	// cached preview was made for can no longer point at another item.
	gen int
	// pending is the item Enter was pressed on before its preview loaded;
	// it opens when the load arrives. -1 when there is none.
	pending int
}

func newScreen(title string, r role) *screen {
	return &screen{title: title, role: r, data: map[int]any{}, errs: map[int]error{}, inflight: -1, vp: viewport.New(), pending: -1}
}

type viewer struct {
	ctx      context.Context
	src      Source
	scope    query.Filter // Accounts, Dirs and Tools narrow the session list
	loc      *time.Location
	stack    []*screen
	w, h     int
	opt      render.LogOptions
	tools    bool   // the turn preview is one tool call, not the whole transcript
	toolN    int    // which call, when tools is on
	toolAt   string // the list item toolN belongs to
	allTurns bool
	sortCost bool
	filter   bool   // the filter line has the keyboard
	query    string // what is typed in it
	help     bool
	status   string
	rendered map[string]string

	showHidden bool          // the sessions screen lists only hidden sessions
	confirm    *confirmation // a question in the footer, answered by the next key
	edit       *editLine     // a line typed in the footer, such as a new title

	splitPct     int       // user-adjusted left-pane percentage (0 = adaptive default, 20..80)
	splitChanged bool      // true once the user moved or reset the divider
	dragging     bool      // true while dragging the vertical split divider
	dragMoved    bool      // true once MouseMotionMsg moved the divider in this drag
	lastDivClick time.Time // double-click on the divider resets to default
}

type previewMsg struct {
	scr  *screen
	gen  int
	idx  int
	data any
	err  error
}

// maxRendered bounds the cache of rendered previews.
const maxRendered = 64

const (
	minListWidth    = 28
	minPreviewWidth = 36
	minSplitPct     = 20
	maxSplitPct     = 80
	splitStepPct    = 5
)

type statusMsg string

// Options is how the browser opens.
type Options struct {
	Tools     bool      // a turn opens on its tool calls
	Branch    string    // Pi session branch to open (empty = active branch)
	Split     int       // initial left-pane percentage (0 = adaptive default, 20..80)
	SaveSplit func(int) // optional callback invoked on exit when the user resized the split
}

// Run starts the browser at the sessions list, or at a session's turns when
// ref names one. For a multi-branch Pi session opened without --branch, it
// starts directly on the interactive branch tree so the user can see and
// pick a branch immediately (pressing Enter opens that branch's turns).
func Run(ctx context.Context, src Source, ref string, scope query.Filter, opt Options) error {
	v := &viewer{ctx: ctx, src: src, loc: time.Local, rendered: map[string]string{}, scope: scope, opt: render.LogOptions{Tools: opt.Tools}}
	if opt.Split >= minSplitPct && opt.Split <= maxSplitPct {
		v.splitPct = opt.Split
	}
	var first *screen
	var err error
	if ref != "" {
		first, err = v.initialSessionScreen(ref, opt.Branch)
	} else {
		first, err = v.sessionsScreen()
	}
	if err != nil {
		return err
	}
	v.stack = []*screen{first}
	_, err = tea.NewProgram(v, tea.WithContext(ctx)).Run()
	if v.splitChanged && opt.SaveSplit != nil {
		opt.SaveSplit(v.splitPct)
	}
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func (v *viewer) cur() *screen { return v.stack[len(v.stack)-1] }

func (v *viewer) wide() bool { return v.w >= 100 }

func (v *viewer) hasSplit(s *screen) bool {
	return s != nil && v.wide() && !s.full && s.list.previews()
}

func (v *viewer) stopDrag() { v.dragging, v.dragMoved = false, false }

func (v *viewer) clampListWidth(lw int) int {
	hi := v.w - 3 - minPreviewWidth
	if hi < minListWidth {
		return max(1, v.w/2)
	}
	return min(max(lw, minListWidth), hi)
}

// listWidth is the left pane's width in a wide layout for screen s.
// Without a user override, it scales proportionally with the terminal width
// (44% for lists, 48% for branch trees) up to a generous ceiling so wide
// screens do not cram titles on the left while leaving the preview empty.
func (v *viewer) listWidth(s *screen) int {
	if v.splitPct > 0 {
		return v.clampListWidth(v.w * v.splitPct / 100)
	}
	if s != nil && s.role == branchesRole {
		return v.clampListWidth(min(max(v.w*48/100, 48), 120))
	}
	return v.clampListWidth(min(max(v.w*44/100, 44), 116))
}

func (v *viewer) adjustSplit(delta int) tea.Cmd {
	v.stopDrag()
	s := v.cur()
	if !v.hasSplit(s) {
		return nil
	}
	curLW := v.listWidth(s)
	curPct := (curLW*100 + v.w/2) / v.w
	wantPct := min(max(curPct+delta, minSplitPct), maxSplitPct)
	nextLW := v.clampListWidth(v.w * wantPct / 100)
	v.splitPct = min(max((nextLW*100+v.w/2)/v.w, minSplitPct), maxSplitPct)
	v.splitChanged = true
	v.resize()
	v.status = fmt.Sprintf("split %d%% / %d%%  (< > resize · = reset)", v.splitPct, 100-v.splitPct)
	return v.sync()
}

func (v *viewer) resetSplit() tea.Cmd {
	v.stopDrag()
	s := v.cur()
	if !v.hasSplit(s) {
		return nil
	}
	v.splitPct = 0
	v.splitChanged = true
	v.resize()
	v.status = "split reset to default"
	return v.sync()
}

// onTurn reports whether s's currently selected row previews a single turn
// (either on turnsRole or on an inline expanded turn row inside branchesRole).
func (v *viewer) onTurn(s *screen) bool {
	if s.role == turnsRole {
		return true
	}
	if s.role == branchesRole {
		if idx := s.list.selected(); idx >= 0 {
			return s.list.all[idx].isTurn
		}
	}
	return false
}

func (v *viewer) bodyHeight() int { return max(1, v.h-2) }

// previewWidth is the width the preview is rendered for.
func (v *viewer) previewWidth(s *screen) int {
	if v.wide() && !s.full {
		return v.w - v.listWidth(s) - 3
	}
	return max(1, v.w-2)
}

func (v *viewer) Init() tea.Cmd { return nil }

func (v *viewer) term(w int) render.Term {
	return render.Term{Width: w, Color: true, Now: time.Now(), Loc: v.loc}
}

// capture renders into a string for a w-cell column.
func (v *viewer) capture(w int, draw func(render.Term)) string {
	var b bytes.Buffer
	t := v.term(w)
	t.W = &b
	draw(t)
	return strings.TrimRight(b.String(), "\n")
}

// sync loads or shows the selected item's preview.
func (v *viewer) sync() tea.Cmd {
	s := v.cur()
	idx := s.list.selected()
	if idx < 0 {
		s.vp.SetContent("")
		s.shown = ""
		return nil
	}
	it := s.list.all[idx]
	if it.load == nil {
		return nil
	}
	if v.tools && !v.onTurn(s) {
		v.tools = false
	}
	w := v.previewWidth(s)
	itemKey := itemKey(s, idx)
	if v.tools {
		v.toolFor(itemKey)
	}
	toolKey := fmt.Sprintf("/tool:%t:%d", v.tools, v.toolN)
	key := fmt.Sprintf("%s%d/%v%s", itemKey, w, v.opt, toolKey)
	if s.shown == key {
		return nil
	}
	if data, ok := s.data[idx]; ok {
		content, ok := v.rendered[key]
		if !ok {
			content = clamp(it.draw(v, data, w), w)
			if err := s.errs[idx]; err != nil {
				content += "\n\n" + warn(err.Error())
			}
			if len(v.rendered) >= maxRendered {
				clear(v.rendered)
			}
			v.rendered[key] = content
		}
		top := s.shown == "" || !strings.HasPrefix(s.shown, itemKey) || !strings.HasSuffix(s.shown, toolKey)
		s.vp.SetContent(content)
		if top {
			s.vp.GotoTop()
		}
		s.shown = key
		return nil
	}
	if err := s.errs[idx]; err != nil {
		s.vp.SetContent(warn(err.Error()))
		s.shown = key
		return nil
	}
	s.vp.SetContent(dim("loading…"))
	s.shown = ""
	if s.inflight >= 0 {
		return nil // when that load lands, the item selected then loads
	}
	s.inflight = idx
	gen := s.gen
	return func() tea.Msg {
		data, err := it.load()
		return previewMsg{scr: s, gen: gen, idx: idx, data: data, err: err}
	}
}

func (v *viewer) resize() {
	for _, s := range v.stack {
		s.vp.SetWidth(v.previewWidth(s))
		s.vp.SetHeight(v.bodyHeight())
	}
}

func (v *viewer) push(s *screen) tea.Cmd {
	if s == nil {
		return nil
	}
	v.stack = append(v.stack, s)
	v.resize()
	return v.sync()
}

func (v *viewer) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		v.stopDrag()
		v.w, v.h = msg.Width, msg.Height
		v.resize()
		return v, v.sync()
	case previewMsg:
		s := msg.scr
		s.inflight = -1
		if msg.gen != s.gen {
			// Loaded for items that have since been rebuilt; load what is
			// selected now instead.
			if s == v.cur() {
				return v, v.sync()
			}
			return v, nil
		}
		if msg.data != nil {
			s.data[msg.idx] = msg.data
		}
		if msg.err != nil {
			s.errs[msg.idx] = msg.err
		}
		if s != v.cur() {
			return v, nil
		}
		if s.pending == msg.idx && s.list.selected() == msg.idx {
			s.pending = -1
			if data, ok := s.data[msg.idx]; ok {
				if next := s.list.all[msg.idx].open(data); next != nil {
					return v, v.push(next)
				}
			}
		}
		return v, v.sync()
	case tea.PasteMsg:
		if v.edit != nil {
			v.edit.add(strings.Join(strings.Fields(msg.Content), " "))
			return v, nil
		}
		if v.filter {
			v.query += strings.Join(strings.Fields(msg.Content), " ")
			s := v.cur()
			s.list.filter = v.query
			s.list.apply()
			s.list.top()
			return v, v.sync()
		}
		return v, nil
	case statusMsg:
		v.status = string(msg)
		return v, nil
	case sessionsLoaded:
		return v, v.applySessions(msg)
	case tea.MouseWheelMsg:
		v.stopDrag()
		return v, v.wheel(msg.Mouse())
	case tea.MouseClickMsg:
		return v, v.click(msg.Mouse())
	case tea.MouseMotionMsg:
		return v, v.dragSplit(msg.Mouse())
	case tea.MouseReleaseMsg:
		return v, v.endDrag()
	case tea.KeyPressMsg:
		v.stopDrag()
		return v, v.key(msg)
	}
	return v, nil
}

func (v *viewer) key(msg tea.KeyPressMsg) tea.Cmd {
	s := v.cur()
	k := msg.String()
	v.status = ""
	s.pending = -1
	if c := v.confirm; c != nil {
		v.confirm = nil
		if k == "y" || k == "enter" {
			return c.yes()
		}
		v.status = "left as it was"
		return nil
	}
	if e := v.edit; e != nil {
		return v.editKey(e, msg)
	}
	if v.filter {
		switch k {
		case "esc":
			v.filter, v.query = false, ""
		case "enter", "down", "up", "tab":
			v.filter = false
			return v.sync()
		case "backspace":
			if r := []rune(v.query); len(r) > 0 {
				v.query = string(r[:len(r)-1])
			}
		case "ctrl+u":
			v.query = ""
		case "ctrl+c":
			return tea.Quit
		default:
			if msg.Text == "" {
				return nil
			}
			v.query += msg.Text
		}
		s.list.filter = v.query
		s.list.apply()
		s.list.top()
		return v.sync()
	}
	if v.help {
		v.help = false
		if k == "ctrl+c" {
			return tea.Quit
		}
		return nil
	}
	page := v.bodyHeight() - 1
	previewKeys := s.focus || s.full
	if s.role == sessionsRole && !previewKeys {
		if cmd, ok := v.sessionKey(s, k); ok {
			return cmd
		}
	}
	if s.role == branchesRole && !previewKeys {
		if cmd, ok := v.branchKey(s, k); ok {
			return cmd
		}
	}
	switch k {
	case "ctrl+c", "q":
		return tea.Quit
	case "?":
		v.help = true
	case "/":
		v.filter = true
		s.focus, s.full = false, false
		v.query = s.list.filter
		return nil
	case "esc", "backspace", "left", "h":
		switch {
		case v.tools && v.onTurn(s):
			v.tools = false
			return v.sync()
		case s.full:
			s.full = false
			v.resize()
			return v.sync()
		case s.focus:
			s.focus = false
		case s.list.filter != "":
			s.list.filter = ""
			s.list.apply()
			return v.sync()
		case len(v.stack) > 1:
			v.stack = v.stack[:len(v.stack)-1]
			v.resize()
			return v.sync()
		}
	case "tab":
		if v.wide() {
			s.focus = !s.focus
		}
	case "right", "l":
		if v.wide() {
			s.focus = true
		} else {
			s.full = true
			v.resize()
			return v.sync()
		}
	case "enter":
		idx := s.list.selected()
		if idx < 0 {
			return nil
		}
		it := s.list.all[idx]
		if it.open != nil {
			if data, ok := s.data[idx]; ok || it.load == nil {
				return v.push(it.open(data))
			}
			if err := s.errs[idx]; err != nil {
				v.status = err.Error()
				return nil
			}
			// Open it as soon as it has loaded.
			s.pending = idx
			return v.sync()
		}
		if v.wide() {
			s.focus = true
		} else {
			s.full = true
			v.resize()
			return v.sync()
		}
	case "B", "b":
		if k == "b" && previewKeys {
			s.vp.ScrollUp(page)
			break
		}
		if s.role == branchesRole {
			return v.openSoloBranch(s)
		}
		if s.role == turnsRole && s.hasBranches {
			return v.openBranchesScreen(s)
		}
		if s.role == sessionsRole {
			if idx := s.list.selected(); idx >= 0 && s.list.all[idx].branches {
				return v.openBranchesScreen(s)
			}
		}
		if k == "b" {
			s.list.move(-page)
		} else {
			v.status = "no branches in this session"
		}
	case "o":
		idx := s.list.selected()
		if idx < 0 {
			return nil
		}
		if s.list.all[idx].children == nil {
			v.status = "no agents here"
			return nil
		}
		data, ok := s.data[idx]
		if !ok {
			v.status = "still loading"
			return nil
		}
		if c := s.list.all[idx].children(data); c != nil {
			return v.push(c)
		}
		v.status = "no agents here"
	case "y":
		idx := s.list.selected()
		if idx < 0 {
			return nil
		}
		if s.list.all[idx].copy == nil {
			v.status = "nothing to copy here"
			return nil
		}
		data, ok := s.data[idx]
		if !ok && s.errs[idx] == nil {
			v.status = "still loading"
			return nil
		}
		text := s.list.all[idx].copy(data)
		if text == "" {
			v.status = "nothing to copy"
			return nil
		}
		return copyText(text, s.list.all[idx].copyLabel)
	case "t":
		v.opt.Tools = !v.opt.Tools
		return v.sync()
	case "[":
		if !v.onTurn(s) || !v.tools {
			return nil
		}
		v.stepTool(s, -1)
		return v.sync()
	case "]":
		if !v.onTurn(s) {
			return nil
		}
		if !v.tools {
			v.tools = true
			v.toolN = 0
			s.focus = true
			v.stepTool(s, 0)
			return v.sync()
		}
		v.stepTool(s, 1)
		return v.sync()
	case "T":
		v.opt.Thinking = !v.opt.Thinking
		return v.sync()
	case "c":
		v.opt.Context = !v.opt.Context
		return v.sync()
	case "r":
		v.opt.Raw = !v.opt.Raw
		return v.sync()
	case "s", "a":
		if s.role != turnsRole {
			return nil
		}
		if k == "s" {
			v.sortCost = !v.sortCost
		} else {
			v.allTurns = !v.allTurns
		}
		if err := v.refresh(s); err != nil {
			v.status = err.Error()
		}
		return v.sync()
	case "down", "j":
		if previewKeys {
			s.vp.ScrollDown(1)
		} else {
			s.list.move(1)
		}
	case "up", "k":
		if previewKeys {
			s.vp.ScrollUp(1)
		} else {
			s.list.move(-1)
		}
	case "pgdown", "ctrl+d", "space", "f":
		if previewKeys || k == "space" {
			s.vp.ScrollDown(page)
		} else {
			s.list.move(page)
		}
	case "pgup", "ctrl+u":
		if previewKeys {
			s.vp.ScrollUp(page)
		} else {
			s.list.move(-page)
		}
	case "home", "g":
		if previewKeys {
			s.vp.GotoTop()
		} else {
			s.list.top()
		}
	case "end", "G":
		if previewKeys {
			s.vp.GotoBottom()
		} else {
			s.list.bottom()
		}
	case "J":
		s.vp.ScrollDown(3)
	case "K":
		s.vp.ScrollUp(3)
	case "<":
		return v.adjustSplit(-splitStepPct)
	case ">":
		return v.adjustSplit(splitStepPct)
	case "=":
		return v.resetSplit()
	}
	return v.sync()
}

// refresh rebuilds a screen's items after a sort or a toggle, keeping the
// selected item when it is still there. On an error the screen keeps its
// items.
func (v *viewer) refresh(s *screen) error {
	items, err := s.rebuild(v)
	if err != nil {
		return err
	}
	v.replace(s, items)
	return nil
}

// replace gives a screen new items and keeps the selected item selected.
// What was loaded for the old items is dropped, since an index may now name
// another item; a load still running keeps its place until it lands.
func (v *viewer) replace(s *screen, items []item) {
	keep := ""
	if idx := s.list.selected(); idx >= 0 {
		keep = s.list.all[idx].id
	}
	s.list.set(items)
	s.data, s.errs, s.shown = map[int]any{}, map[int]error{}, ""
	s.gen++
	s.pending = -1
	if keep == "" {
		return
	}
	for i, it := range s.list.all {
		if it.id == keep {
			s.list.selectIndex(i)
			break
		}
	}
}

func (v *viewer) wheel(m tea.Mouse) tea.Cmd {
	s := v.cur()
	inPreview := s.full || (v.wide() && m.X > v.listWidth(s))
	d := 3
	if m.Button == tea.MouseWheelUp {
		d = -3
	} else if m.Button != tea.MouseWheelDown {
		return nil
	}
	if inPreview {
		if d > 0 {
			s.vp.ScrollDown(d)
		} else {
			s.vp.ScrollUp(-d)
		}
		return nil
	}
	s.list.move(d / 3)
	return v.sync()
}

func (v *viewer) click(m tea.Mouse) tea.Cmd {
	s := v.cur()
	if v.help {
		v.stopDrag()
		v.help = false
		return nil
	}
	s.pending = -1
	if v.filter || v.edit != nil || v.confirm != nil || m.Button != tea.MouseLeft || s.full || m.Y < 1 || m.Y > v.bodyHeight() {
		v.stopDrag()
		return nil
	}
	if v.hasSplit(s) {
		lw := v.listWidth(s)
		if m.X == lw || m.X == lw+1 {
			now := time.Now()
			if !v.lastDivClick.IsZero() && now.Sub(v.lastDivClick) <= 350*time.Millisecond {
				v.lastDivClick = time.Time{}
				return v.resetSplit()
			}
			v.lastDivClick = now
			v.dragging = true
			v.dragMoved = false
			return nil
		}
		v.stopDrag()
		v.lastDivClick = time.Time{}
		if m.X > lw+1 {
			s.focus = true
			return nil
		}
	} else {
		v.stopDrag()
	}
	row := s.list.offset + m.Y - 1
	if row < len(s.list.shown) && !s.list.isHeader(row) {
		same := s.list.cursor == row && !s.focus
		s.list.cursor = row
		s.focus = false
		if same && s.role == branchesRole {
			idx := s.list.shown[row]
			if !s.list.all[idx].isTurn {
				return v.toggleBranchExpand(s, s.list.all[idx].id, nil)
			}
		}
	}
	return v.sync()
}

func (v *viewer) dragSplit(m tea.Mouse) tea.Cmd {
	if !v.dragging {
		return nil
	}
	if m.Button == tea.MouseNone || !v.hasSplit(v.cur()) {
		return v.endDrag()
	}
	targetLW := v.clampListWidth(m.X)
	pct := min(max((targetLW*100+v.w/2)/v.w, minSplitPct), maxSplitPct)
	v.splitPct = pct
	v.splitChanged = true
	v.dragMoved = true
	// Update viewport bounds live without re-rendering markdown on every cell;
	// endDrag runs sync() once on release for a sharp final re-wrap.
	v.resize()
	v.status = fmt.Sprintf("split %d%% / %d%%", pct, 100-pct)
	return nil
}

func (v *viewer) endDrag() tea.Cmd {
	if !v.dragging {
		return nil
	}
	moved := v.dragMoved
	v.stopDrag()
	if moved {
		v.lastDivClick = time.Time{}
		v.resize()
		v.status = fmt.Sprintf("split %d%% / %d%%  (= resets)", v.splitPct, 100-v.splitPct)
		return v.sync()
	}
	return nil
}

// copyText puts text on the clipboard: through pbcopy, wl-copy or xclip
// when one is installed, else with the terminal's OSC 52 sequence.
func copyText(text, what string) tea.Cmd {
	if what == "" {
		what = "prompt"
	}
	for _, c := range [][]string{{"pbcopy"}, {"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"clip"}} {
		if _, err := exec.LookPath(c[0]); err == nil {
			return func() tea.Msg {
				cmd := exec.Command(c[0], c[1:]...)
				cmd.Stdin = strings.NewReader(text)
				if err := cmd.Run(); err != nil {
					return statusMsg("copy failed: " + err.Error())
				}
				if what == "prompt" {
					return statusMsg(fmt.Sprintf("copied the prompt (%d characters)", len([]rune(text))))
				}
				return statusMsg(fmt.Sprintf("copied %s %s", what, text))
			}
		}
	}
	return tea.Batch(tea.SetClipboard(text), func() tea.Msg { return statusMsg("copied " + what) })
}

func (v *viewer) View() tea.View {
	view := tea.NewView("")
	view.AltScreen = true
	view.MouseMode = tea.MouseModeCellMotion
	view.WindowTitle = "ccli"
	if v.w == 0 || v.h == 0 {
		return view
	}
	s := v.cur()
	lines := []string{v.header()}
	body := v.bodyHeight()
	switch {
	case v.help:
		lines = append(lines, v.helpLines(body)...)
	case s.full:
		for _, ln := range strings.Split(s.vp.View(), "\n")[:min(body, len(strings.Split(s.vp.View(), "\n")))] {
			lines = append(lines, fitLine(" "+ln, v.w))
		}
	case v.wide() && s.list.previews():
		lw := v.listWidth(s)
		left := s.list.view(lw, body, !s.focus)
		right := strings.Split(s.vp.View(), "\n")
		sep := dim("│")
		if v.dragging {
			sep = accent("┃")
		} else if s.focus {
			sep = accent("│")
		}
		for i := 0; i < body; i++ {
			r := ""
			if i < len(right) {
				r = right[i]
			}
			lines = append(lines, left[i]+sep+" "+fitLine(r, v.w-lw-2))
		}
	default:
		lines = append(lines, s.list.view(v.w, body, true)...)
	}
	for len(lines) < v.h-1 {
		lines = append(lines, "")
	}
	lines = append(lines[:v.h-1], v.footer())
	view.SetContent(strings.Join(lines, "\n"))
	return view
}

func (v *viewer) header() string {
	var crumbs []string
	for i, s := range v.stack {
		t := s.title
		if s.role == runRole {
			t = "workflow run " + t
		}
		if s.role == turnsRole && s.branchID != "" && i > 0 && v.stack[i-1].role == branchesRole && v.stack[i-1].sessionRef == s.sessionRef {
			t = "branch " + s.branchTag
		}
		crumbs = append(crumbs, t)
	}
	left := accent("ccli") + dim(" › ") + strings.Join(crumbs, dim(" › "))
	s := v.cur()
	right := s.hint
	switch s.role {
	case turnsRole:
		if v.sortCost {
			right += " · by cost"
		}
		if v.allTurns {
			right += " · all turns"
		}
	case branchesRole:
		if s.branchMode != branchViewGraph {
			right += " · " + s.branchMode.label()
		}
		if v.allTurns {
			right += " · all turns"
		}
	case sessionsRole:
		if n := len(s.list.marked); n > 0 {
			right += fmt.Sprintf(" · %d marked", n)
		}
	}
	if f := s.list.filter; f != "" {
		right += fmt.Sprintf(" · /%s %d", f, len(s.list.shown))
	}
	right = dim(right)
	room := v.w - ansi.StringWidth(right) - 1
	// Keep the rightmost crumb visible when a long session title would otherwise
	// push it past the header width (e.g. `session › branch 804b3f2f`).
	if ansi.StringWidth(left) > max(10, room) && len(crumbs) >= 2 {
		tail := dim(" › ") + crumbs[len(crumbs)-1]
		headRoom := max(10, room) - ansi.StringWidth(tail)
		if headRoom >= 10 {
			head := accent("ccli") + dim(" › ") + strings.Join(crumbs[:len(crumbs)-1], dim(" › "))
			left = ansi.Truncate(head, headRoom, "…") + tail
		}
	}
	return fitLine(ansi.Truncate(left, max(10, room), "…"), max(10, room)) + " " + right
}

func (v *viewer) footer() string {
	if v.filter {
		return fitLine(accent(" /")+v.query+"\x1b[7m \x1b[0m"+dim("  enter keeps it · esc clears"), v.w)
	}
	if c := v.confirm; c != nil {
		return fitLine(warn(" "+c.question)+dim("  y yes · any other key no"), v.w)
	}
	if e := v.edit; e != nil {
		return v.editFooter(e)
	}
	if v.status != "" {
		return fitLine(warn(v.status), v.w)
	}
	s := v.cur()
	// Only the keys that do something for the selected row.
	var it item
	if idx := s.list.selected(); idx >= 0 {
		it = s.list.all[idx]
	}
	var keys []string
	switch {
	case s.focus || s.full:
		switch {
		case v.onTurn(s) && v.tools:
			keys = []string{"↑↓ scroll", "[ ] tool", "esc transcript"}
		case v.onTurn(s):
			keys = []string{"↑↓ scroll", "space page", "esc back", "t expand", "] tools", "T thinking", "c context"}
		case it.transcript:
			keys = []string{"↑↓ scroll", "space page", "esc back", "t tools", "T thinking", "c context"}
		default:
			keys = []string{"↑↓ scroll", "space page", "esc back"}
		}
		if it.children != nil {
			keys = append(keys, "o agents")
		}
		if it.copy != nil {
			if it.copyLabel != "" {
				keys = append(keys, "y copy "+it.copyLabel)
			} else {
				keys = append(keys, "y copy prompt")
			}
		}
	default:
		keys = []string{"↑↓ move", "enter open"}
		switch s.role {
		case sessionsRole:
			if it.branches {
				keys = append(keys, accent("b/B branches"))
			}
			keys = append(keys, "/ filter")
			if v.showHidden {
				keys = append(keys, "m mark", "u bring back", "# tag", "H all sessions")
			} else {
				keys = append(keys, "m mark", "x hide", "# tag", "H hidden")
			}
		case turnsRole:
			if s.hasBranches {
				keys = append(keys, accent("b branch tree"))
			}
			keys = append(keys, "/ filter")
			if v.tools {
				keys = append(keys, "[ ] tool", "esc transcript", "o agents", "y copy prompt")
			} else {
				keys = append(keys, "s sort", "a all turns", "t expand", "] tools", "o agents", "y copy prompt")
			}
		case branchesRole:
			if it.isTurn {
				if v.tools {
					keys = []string{"↑↓ move", "[ ] tool", "esc transcript", "← branch", accent("b solo branch"), "o agents", "y copy prompt"}
				} else {
					keys = []string{"↑↓ move", "enter preview", "← branch", accent("b solo branch"), "t expand", "] tools", "o agents", "y copy prompt", "/ filter"}
				}
			} else {
				keys = []string{"↑↓ move", "enter expand", accent("b solo branch"), "e/E all", "v view", "p fork", "y copy id", "/ filter"}
			}
		default:
			keys = append(keys, "/ filter")
			if it.children != nil {
				keys = append(keys, "o agents")
			}
		}
		if len(v.stack) > 1 {
			keys = append(keys, "esc back")
		}
	}
	keys = append(keys, "? help", "q quit")
	parts := make([]string, len(keys))
	for i, k := range keys {
		if strings.Contains(k, "\x1b[") {
			parts[i] = k
		} else {
			parts[i] = dim(k)
		}
	}
	return fitLine(" "+strings.Join(parts, dim(" · ")), v.w)
}

func (v *viewer) helpLines(n int) []string {
	help := []string{
		"",
		bold("  Moving"),
		"  ↑ ↓ j k        move in the list, or scroll the preview when it has focus",
		"  pgup pgdn      a page; g G the top and bottom; J K scroll the preview from the list",
		"  enter          open: a session's turns, a workflow run's agents; on a turn, focus its preview",
		"  tab → l        focus the preview; esc ← h goes back a level",
		"  < > =          move the split divider left or right, or reset to default (saved)",
		"  mouse          wheel scrolls the pane under the pointer; click selects; drag │ resizes",
		"",
		bold("  Sessions"),
		"  m              mark the session, to hide several at once (/ then m to pick from a filter)",
		"  x              hide the marked sessions, or the selected one: lists leave them out",
		"  H              list only hidden sessions, where u brings them back",
		"  #              tag the session: a label shown next to its title; an empty tag removes it",
		"  b / B          list the branch tree of a multi-branch Pi session",
		"",
		bold("  Branches (Pi)"),
		"  enter / space  expand or collapse a segment's turns right inside the tree",
		"  → l / ← h      expand a segment, or collapse / jump back to its segment from a turn",
		"  b / B          solo this complete branch (root to here, with full-branch / filter & s sort); b again returns to the tree",
		"  e / E          expand all or collapse all segments in the tree",
		"  o              on a turn: its agents; on a segment: solo this branch",
		"  v / F / L      cycle graph -> forks -> leaves, or toggle forks / leaves directly",
		"  p / 0 / [ ]    jump to parent fork, active leaf, or step between leaves",
		"  y              copy the entry id (on a segment) or the prompt (on an expanded turn)",
		"",
		bold("  Turns"),
		"  /              filter the list by what the prompt says",
		"  s              sort by cost (the turn's own calls plus the agents it started) or by order",
		"  a              include turns started by tasks, other sessions and the system",
		"  o              list the subagents and workflow runs the turn started",
		"  y              copy the prompt to the clipboard",
		"",
		bold("  Preview"),
		"  t              expand each tool call where it happened in the turn",
		"  ]              a page of only the tool calls; [ ] moves between them",
		"  T              the model's thinking",
		"  c              text Claude Code added: skills, reminders, peer messages",
		"  r              prompts and replies as recorded, without markdown",
		"",
		dim("  any key closes this"),
	}
	out := make([]string, n)
	for i := range out {
		if i < len(help) {
			out[i] = fitLine(help[i], v.w)
		}
	}
	return out
}

// clamp cuts every line of s to at most w cells: a line wider than the
// preview would make the viewport pad all lines to it.
func clamp(s string, w int) string {
	// A tab measures as no width here but takes several cells on screen.
	lines := strings.Split(strings.ReplaceAll(s, "\t", "    "), "\n")
	for i, ln := range lines {
		if ansi.StringWidth(ln) > w {
			lines[i] = ansi.Truncate(ln, w, "…")
		}
	}
	return strings.Join(lines, "\n")
}
