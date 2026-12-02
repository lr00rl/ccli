package tui

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// item is one row of a list screen and what it previews.
type item struct {
	row    func(w int) string // the row's text, at most w cells
	search string             // lower-cased text the filter matches
	tag    string             // what # offers to edit: a session's tag
	id     string             // stable across rebuilds, to keep the selection
	dim    bool               // turns nobody typed, and the like
	// header marks a group title: it cannot be selected and stays shown
	// while any item under it, up to the next header, passes the filter.
	header bool

	// load fetches what the preview shows; draw renders it. A nil load
	// means the row has no preview.
	load func() (any, error)
	draw func(v *viewer, data any, w int) string
	// open returns the screen Enter opens, or nil to focus the preview.
	open func(data any) *screen
	// children returns the screen "o" opens: the agents a turn or an agent
	// started. Nil when there are none.
	children func(data any) *screen
	// copy returns the text "y" puts on the clipboard (the prompt, or an entry id).
	copy      func(data any) string
	copyLabel string // optional label for copy status message (default "prompt")
	// transcript marks a preview that shows a transcript, which t, T and c
	// change; a session's summary or a run's agents do not follow them.
	transcript bool
	// branches marks a session row that has multiple Pi branches (so the
	// footer offers b/B).
	branches bool
	// active marks the current active leaf on a branchesRole screen.
	active bool
	// isLeaf marks a leaf segment on a branchesRole screen (for [ / ] jumping).
	isLeaf bool
	// isTurn marks an inline expanded turn row inside branchesRole.
	isTurn bool
	// turnSeq is the turn number for turn rows (on turnsRole and expanded
	// turns inside branchesRole).
	turnSeq int
	// parentID links an inline expanded turn row back to its segment EndID.
	parentID string
}

// list is a filtered, scrollable selection over items.
type list struct {
	all    []item
	shown  []int // indexes into all, after the filter
	cursor int   // index into shown
	offset int   // first shown row on screen
	filter string
	marked map[string]bool // ids of marked items
}

func (l *list) set(items []item) {
	l.all = items
	l.apply()
}

func (l *list) apply() {
	l.shown = l.shown[:0]
	q := strings.ToLower(strings.TrimSpace(l.filter))
	head := -1 // the header whose items have not matched yet
	for i, it := range l.all {
		switch {
		case it.header:
			head = i
		case q == "" || strings.Contains(it.search, q):
			if head >= 0 {
				l.shown = append(l.shown, head)
				head = -1
			}
			l.shown = append(l.shown, i)
		}
	}
	if l.cursor >= len(l.shown) {
		l.cursor = max(0, len(l.shown)-1)
	}
	l.settle(1)
}

// isHeader reports whether shown row c is a group title.
func (l *list) isHeader(c int) bool { return l.all[l.shown[c]].header }

// settle moves the cursor off a header, in direction d first.
func (l *list) settle(d int) {
	for _, dir := range []int{d, -d} {
		c := l.cursor
		for c >= 0 && c < len(l.shown) && l.isHeader(c) {
			c += dir
		}
		if c >= 0 && c < len(l.shown) {
			l.cursor = c
			return
		}
	}
}

// top and bottom select the first and the last item.
func (l *list) top()    { l.cursor = 0; l.settle(1) }
func (l *list) bottom() { l.cursor = max(0, len(l.shown)-1); l.settle(-1) }

// selected returns the index into all of the selected item, or -1.
func (l *list) selected() int {
	if len(l.shown) == 0 || l.isHeader(l.cursor) {
		return -1
	}
	return l.shown[l.cursor]
}

// previews reports whether any item has a preview.
func (l *list) previews() bool {
	for _, it := range l.all {
		if it.load != nil {
			return true
		}
	}
	return false
}

// selectIndex moves the cursor to the item with index i into all, if shown.
func (l *list) selectIndex(i int) {
	for c, idx := range l.shown {
		if idx == i {
			l.cursor = c
			return
		}
	}
}

func (l *list) move(d int) {
	if len(l.shown) == 0 {
		return
	}
	l.cursor = min(max(l.cursor+d, 0), len(l.shown)-1)
	if d < 0 {
		l.settle(-1)
	} else {
		l.settle(1)
	}
}

func (l *list) scrollInto(height int) {
	if height <= 0 {
		return
	}
	if l.cursor < l.offset {
		l.offset = l.cursor
	}
	// Scrolling up to the first item of a group brings its title along.
	if l.cursor == l.offset && l.cursor > 0 && l.isHeader(l.cursor-1) && height > 1 {
		l.offset--
	}
	if l.cursor >= l.offset+height {
		l.offset = l.cursor - height + 1
	}
	if maxOff := max(0, len(l.shown)-height); l.offset > maxOff {
		l.offset = maxOff
	}
}

// view renders height rows, each exactly w cells wide.
func (l *list) view(w, height int, focused bool) []string {
	l.scrollInto(height)
	out := make([]string, 0, height)
	for r := 0; r < height; r++ {
		c := l.offset + r
		if c >= len(l.shown) {
			out = append(out, strings.Repeat(" ", w))
			continue
		}
		it := l.all[l.shown[c]]
		if it.header {
			out = append(out, fitLine(it.row(w), w))
			continue
		}
		text := it.row(w - 2)
		if it.dim {
			text = dim(ansi.Strip(text))
		}
		bar, tick := " ", " "
		if c == l.cursor {
			if focused {
				bar = accent("▌")
			} else {
				bar = dim("▌")
			}
			text = bold(ansi.Strip(text))
		}
		if l.marked[it.id] {
			tick = accent("✓")
		}
		out = append(out, fitLine(bar+tick+text, w))
	}
	return out
}

// fitLine cuts or pads s to exactly w cells.
func fitLine(s string, w int) string {
	n := ansi.StringWidth(s)
	if n > w {
		s = ansi.Truncate(s, w, "…")
		n = ansi.StringWidth(s)
	}
	return s + strings.Repeat(" ", max(0, w-n))
}

// Colors match the command line views: one accent, green for money, amber
// for warnings, grey for secondary text.
func paint(code, s string) string {
	if s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func dim(s string) string    { return paint("38;5;245", s) }
func bold(s string) string   { return paint("1", s) }
func accent(s string) string { return paint("38;5;75", s) }
func money(s string) string  { return paint("38;5;114", s) }
func warn(s string) string   { return paint("38;5;214", s) }
func tagged(s string) string { return paint("38;5;180", s) }

// toggleMark marks the item with id, or clears its mark.
func (l *list) toggleMark(id string) {
	if l.marked[id] {
		delete(l.marked, id)
		return
	}
	if l.marked == nil {
		l.marked = map[string]bool{}
	}
	l.marked[id] = true
}

// targets are the ids of the marked items in list order, or the selected
// item's id when none is marked.
func (l *list) targets() []string {
	var ids []string
	for _, it := range l.all {
		if l.marked[it.id] {
			ids = append(ids, it.id)
		}
	}
	if len(ids) == 0 {
		if idx := l.selected(); idx >= 0 {
			ids = append(ids, l.all[idx].id)
		}
	}
	return ids
}

// offScreen counts the marked items the filter is hiding.
func (l *list) offScreen() int {
	shown := map[string]bool{}
	for _, i := range l.shown {
		shown[l.all[i].id] = true
	}
	n := 0
	for id := range l.marked {
		if !shown[id] {
			n++
		}
	}
	return n
}
