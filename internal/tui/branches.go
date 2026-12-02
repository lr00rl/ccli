package tui

import (
	"fmt"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/render"
)

// branchViewMode filters the branchesRole screen between the full tree graph,
// fork points only, and leaves only.
type branchViewMode int

const (
	branchViewGraph branchViewMode = iota
	branchViewForks
	branchViewLeaves
)

func (m branchViewMode) label() string {
	switch m {
	case branchViewForks:
		return "forks"
	case branchViewLeaves:
		return "leaves"
	default:
		return "graph"
	}
}

type branchPreviewData struct {
	row          query.BranchRow
	segmentTurns []query.TurnRow
}

// buildBranchMeta computes per-segment lookup tables once when opening a
// session's branch tree:
//   - leafRef[id]: a descendant leaf EndID (preferring the active leaf on the
//     active path) so ancestor segments share one cached BranchTurns parse.
//   - ancPrompts[id]: cumulative user-prompt count of all strict ancestors.
//   - hasKids[id]: whether the segment forks into child segments.
func buildBranchMeta(branches []query.BranchRow) (leafRef map[string]string, ancPrompts map[string]int, hasKids map[string]bool) {
	byID := make(map[string]query.BranchRow, len(branches))
	kids := make(map[string][]string, len(branches))
	hasKids = make(map[string]bool, len(branches))
	for _, b := range branches {
		byID[b.EndID] = b
		if b.ParentEndID != "" {
			kids[b.ParentEndID] = append(kids[b.ParentEndID], b.EndID)
			hasKids[b.ParentEndID] = true
		}
	}

	ancPrompts = make(map[string]int, len(branches))
	for _, b := range branches {
		sum := 0
		seen := map[string]bool{b.EndID: true}
		for pid := b.ParentEndID; pid != "" && !seen[pid]; {
			seen[pid] = true
			p, ok := byID[pid]
			if !ok {
				break
			}
			sum += p.Prompts
			pid = p.ParentEndID
		}
		ancPrompts[b.EndID] = sum
	}

	leafRef = make(map[string]string, len(branches))
	var pickLeaf func(id string, seen map[string]bool) string
	pickLeaf = func(id string, seen map[string]bool) string {
		if v, ok := leafRef[id]; ok {
			return v
		}
		b, ok := byID[id]
		if !ok || seen[id] {
			return id
		}
		seen[id] = true
		if b.IsLeaf || len(kids[id]) == 0 {
			leafRef[id] = id
			return id
		}
		// Prefer the child on the active path so every ancestor on the active
		// path shares the active leaf's cached BranchTurns parse.
		for _, cid := range kids[id] {
			if byID[cid].IsActive {
				res := pickLeaf(cid, seen)
				leafRef[id] = res
				return res
			}
		}
		res := pickLeaf(kids[id][0], seen)
		leafRef[id] = res
		return res
	}
	for _, b := range branches {
		pickLeaf(b.EndID, map[string]bool{})
	}
	return leafRef, ancPrompts, hasKids
}

// sliceSegmentTurns extracts the turns belonging strictly to one segment from
// a root-to-leaf turn slice. Every turn on the path belongs to exactly one
// segment with no overlaps or gaps.
func sliceSegmentTurns(all []query.TurnRow, ancPrompts, segPrompts int, isRoot bool) []query.TurnRow {
	var out []query.TurnRow
	h := 0
	endPrompts := ancPrompts + segPrompts
	for _, tr := range all {
		if tr.Kind == "human" {
			h++
		}
		if (isRoot && h == 0) || (h > ancPrompts && h <= endPrompts) {
			out = append(out, tr)
		}
	}
	return out
}

// branchLineage returns the root-to-endID chain of collapsed segments.
func branchLineage(branches []query.BranchRow, endID string) []query.BranchRow {
	if endID == "" || len(branches) == 0 {
		return nil
	}
	byID := make(map[string]query.BranchRow, len(branches))
	for _, b := range branches {
		byID[b.EndID] = b
	}
	var rev []query.BranchRow
	seen := map[string]bool{}
	for id := endID; id != "" && !seen[id]; {
		seen[id] = true
		b, ok := byID[id]
		if !ok {
			break
		}
		rev = append(rev, b)
		id = b.ParentEndID
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}

// branchTurnHeader draws a subtle section header for one segment along a
// single-branch turns screen, matching projectHeader in sessionsScreen.
func branchTurnHeader(b query.BranchRow, shown int) item {
	return item{
		header: true,
		id:     "branch:" + b.EndID,
		row: func(w int) string {
			id := query.ShortID(b.EndID)
			switch {
			case b.IsLeaf && b.IsActive:
				id = bold(id) + " " + paint("38;5;203", "●")
			case b.IsActive:
				id = bold(id)
			default:
				id = accent(id)
			}
			text := " " + id
			if b.Label != "" {
				text += " " + tagged(b.Label)
			}
			meta := render.Plural(shown, "turn")
			if b.Children > 1 {
				meta += fmt.Sprintf(" · %d branches", b.Children)
			}
			text += dim("  " + meta + " ")
			return text + dim(strings.Repeat("─", max(0, w-ansi.StringWidth(text))))
		},
	}
}

// initialSessionScreen picks the starting screen for `ccli view <id>`: a
// multi-branch Pi session opened without --branch lands directly on the
// interactive branch tree; passing --branch opens that branch's turns.
func (v *viewer) initialSessionScreen(ref, branchRef string) (*screen, error) {
	if branchRef == "" {
		if d, err := v.src.Session(v.ctx, ref); err == nil && d != nil && len(d.Branches) > 1 {
			return v.branchesScreen(ref, d, ""), nil
		}
	}
	return v.turnsScreenBranch(ref, branchRef)
}

// openBranchesScreen handles b / B from sessionsRole or turnsRole.
func (v *viewer) openBranchesScreen(s *screen) tea.Cmd {
	var ref string
	focusSeg := ""
	switch s.role {
	case sessionsRole:
		idx := s.list.selected()
		if idx < 0 {
			return nil
		}
		ref = s.list.all[idx].id
	case turnsRole:
		ref = s.sessionRef
		focusSeg = s.branchID
	default:
		return nil
	}
	if ref == "" {
		return nil
	}
	// If we opened turnsRole directly from branchesRole for the same session,
	// pop back instead of stacking duplicate branch screens.
	if s.role == turnsRole && len(v.stack) >= 2 {
		prev := v.stack[len(v.stack)-2]
		if prev.role == branchesRole && prev.sessionRef == ref {
			v.stack = v.stack[:len(v.stack)-1]
			v.resize()
			return v.sync()
		}
	}
	d, err := v.src.Session(v.ctx, ref)
	if err != nil {
		v.status = err.Error()
		return nil
	}
	if len(d.Branches) == 0 {
		v.status = "no branches in this session"
		return nil
	}
	return v.push(v.branchesScreen(ref, d, focusSeg))
}

// openSoloBranch opens the complete single-branch turn view (root -> selected
// segment) from either a segment row or an expanded turn row inside
// branchesRole. When triggered from an expanded turn, the cursor lands on that
// exact turn.
func (v *viewer) openSoloBranch(s *screen) tea.Cmd {
	if s.role != branchesRole {
		return nil
	}
	idx := s.list.selected()
	if idx < 0 {
		return nil
	}
	it := s.list.all[idx]
	segID := it.id
	focusSeq := 0
	if it.isTurn {
		segID = it.parentID
		focusSeq = it.turnSeq
	}
	scr, err := v.turnsScreenBranchAt(s.sessionRef, segID, s.branchDetail, focusSeq)
	if err != nil {
		v.status = err.Error()
		return nil
	}
	// If this branchesRole was pushed on top of an earlier turnsRole for the
	// same session (e.g. started with `ccli view <id> --branch ...` then
	// pressed `b`), drop that stale turnsRole so Esc/b toggles cleanly between
	// tree and solo branch.
	if len(v.stack) >= 2 {
		prev := v.stack[len(v.stack)-2]
		if prev.role == turnsRole && prev.sessionRef == s.sessionRef {
			v.stack = append(v.stack[:len(v.stack)-2], s)
		}
	}
	return v.push(scr)
}

// branchesScreen lists the branch tree of a Pi session with inline turn
// expansion so turns can be browsed in their exact tree position.
func (v *viewer) branchesScreen(ref string, d *query.SessionDetail, focusSegID string) *screen {
	title := d.Title
	if title == "" {
		title = query.ShortID(d.ID)
	}
	leafRef, ancPrompts, hasKids := buildBranchMeta(d.Branches)

	s := newScreen(title, branchesRole)
	s.sessionRef = ref
	s.branchDetail = d
	s.branchMode = branchViewGraph
	s.branchExpanded = map[string]bool{}
	s.branchTurns = map[string][]query.TurnRow{}
	s.branchLeafRef = leafRef
	s.branchAncPrompts = ancPrompts
	s.branchHasKids = hasKids
	s.rebuild = func(v *viewer) ([]item, error) {
		return v.branchItems(s), nil
	}

	// Auto-expand the focused segment (or active leaf) when compact so both
	// the branch tree and its turns are visible immediately.
	for _, b := range d.Branches {
		match := (focusSegID != "" && b.EndID == focusSegID) || (focusSegID == "" && b.IsLeaf && b.IsActive)
		if match && b.Prompts > 0 && b.Prompts <= 15 {
			if turns, err := v.ensureSegmentTurns(s, b); err == nil && len(turns) > 0 {
				s.branchExpanded[b.EndID] = true
			}
			break
		}
	}

	items := v.branchItems(s)
	s.list.set(items)
	selected := false
	if focusSegID != "" {
		for i, it := range items {
			if it.id == focusSegID {
				s.list.selectIndex(i)
				selected = true
				break
			}
		}
	}
	if !selected {
		for i, it := range items {
			if it.active {
				s.list.selectIndex(i)
				break
			}
		}
	}
	v.updateBranchesHint(s, d)
	return s
}

func (v *viewer) updateBranchesHint(s *screen, d *query.SessionDetail) {
	forks := 0
	for _, b := range d.Branches {
		if b.Children > 1 {
			forks++
		}
	}
	leaves := fmt.Sprintf("%d leaves", d.Leaves)
	if d.Leaves == 1 {
		leaves = "1 leaf"
	}
	s.hint = fmt.Sprintf("%s · %s", leaves, render.Plural(forks, "fork"))
}

// ensureSegmentTurns loads and caches the turns belonging strictly to segment
// b on the UI goroutine.
func (v *viewer) ensureSegmentTurns(s *screen, b query.BranchRow) ([]query.TurnRow, error) {
	if turns, ok := s.branchTurns[b.EndID]; ok {
		return turns, nil
	}
	if b.Prompts == 0 && b.ParentEndID != "" {
		s.branchTurns[b.EndID] = nil
		return nil, nil
	}
	target := s.branchLeafRef[b.EndID]
	if target == "" {
		target = b.EndID
	}
	tl, err := v.src.BranchTurns(v.ctx, s.sessionRef, target)
	if err != nil {
		return nil, err
	}
	turns := sliceSegmentTurns(tl.Turns, s.branchAncPrompts[b.EndID], b.Prompts, b.ParentEndID == "")
	s.branchTurns[b.EndID] = turns
	return turns, nil
}

func (v *viewer) branchItems(s *screen) []item {
	d := s.branchDetail
	if d == nil {
		return nil
	}
	var items []item

	appendSegment := func(b query.BranchRow, rowGuides, nextGuides string) {
		expanded := s.branchExpanded[b.EndID]
		items = append(items, v.branchSegmentItem(s, b, rowGuides, expanded))
		if !expanded {
			return
		}
		turns := s.branchTurns[b.EndID]
		turnPrefix := nextGuides
		if s.branchMode == branchViewGraph {
			if s.branchHasKids[b.EndID] {
				turnPrefix += "│ "
			} else {
				turnPrefix += "  "
			}
		} else {
			turnPrefix += "  "
		}
		for _, tr := range turns {
			if !v.allTurns && tr.Kind != "human" {
				continue
			}
			items = append(items, v.branchTurnItem(s, b, tr, turnPrefix))
		}
	}

	switch s.branchMode {
	case branchViewForks:
		for _, b := range d.Branches {
			if b.Children <= 1 {
				continue
			}
			appendSegment(b, "", "")
		}
		return items

	case branchViewLeaves:
		var leaves []query.BranchRow
		for _, b := range d.Branches {
			if b.IsLeaf {
				leaves = append(leaves, b)
			}
		}
		sort.SliceStable(leaves, func(i, j int) bool {
			if leaves[i].IsActive != leaves[j].IsActive {
				return leaves[i].IsActive
			}
			return leaves[i].Last.After(leaves[j].Last)
		})
		for _, b := range leaves {
			appendSegment(b, "", "")
		}
		return items

	default: // branchViewGraph
		kids := map[string][]int{}
		var roots []int
		for i, b := range d.Branches {
			if b.ParentEndID == "" {
				roots = append(roots, i)
			} else {
				kids[b.ParentEndID] = append(kids[b.ParentEndID], i)
			}
		}
		var walk func(idx int, guides string, last, top bool)
		walk = func(idx int, guides string, last, top bool) {
			b := d.Branches[idx]
			rowGuides, nextGuides := guides, guides
			if !top {
				if last {
					rowGuides += "└ "
					nextGuides += "  "
				} else {
					rowGuides += "├ "
					nextGuides += "│ "
				}
			}
			appendSegment(b, rowGuides, nextGuides)
			cs := kids[b.EndID]
			for j, childIdx := range cs {
				walk(childIdx, nextGuides, j == len(cs)-1, false)
			}
		}
		for i, rootIdx := range roots {
			walk(rootIdx, "", i == len(roots)-1, len(roots) == 1)
		}
		return items
	}
}

func (v *viewer) branchSegmentItem(s *screen, b query.BranchRow, rowGuides string, expanded bool) item {
	d := s.branchDetail
	ref := s.sessionRef
	bCopy := b
	mode := s.branchMode
	leafRef := s.branchLeafRef[bCopy.EndID]
	if leafRef == "" {
		leafRef = bCopy.EndID
	}
	ancPrompts := s.branchAncPrompts[bCopy.EndID]
	searchText := bCopy.EndID + " " + bCopy.StartID + " " + bCopy.Label + " " + bCopy.FirstPrompt + " " + bCopy.LastPrompt
	if expanded {
		// Fold expanded turn prompts into the parent segment's search text so
		// `/` filtering keeps matching turns anchored under their segment.
		for _, tr := range s.branchTurns[bCopy.EndID] {
			if v.allTurns || tr.Kind == "human" {
				searchText += " " + tr.Prompt
			}
		}
	}

	return item{
		row: func(w int) string {
			chev := "  "
			if bCopy.Prompts > 0 {
				if expanded {
					chev = accent("▾ ")
				} else {
					chev = dim("▸ ")
				}
			}

			id := query.ShortID(bCopy.EndID)
			switch {
			case bCopy.IsLeaf && bCopy.IsActive:
				id = id + " " + paint("38;5;203", "●")
			case bCopy.IsActive:
				// Plain foreground along the active trunk so it reads cleanly.
			default:
				id = dim(id)
			}

			left := dim(rowGuides) + chev
			if mode == branchViewLeaves && bCopy.IsLeaf {
				left += dim(fmt.Sprintf("#%d ", bCopy.LeafIndex))
			}
			left += id
			if bCopy.Label != "" {
				left += " " + tagged(bCopy.Label)
			}

			var meta []string
			if mode == branchViewForks && bCopy.Children > 1 {
				meta = append(meta, fmt.Sprintf("%d branches", bCopy.Children))
			}
			meta = append(meta, fmt.Sprintf("%dt", bCopy.Prompts))
			if !bCopy.Last.IsZero() {
				meta = append(meta, v.term(0).Ago(bCopy.Last))
			}
			rightMeta := "  " + dim(strings.Join(meta, "  "))

			head := bCopy.FirstPrompt
			if head == "" {
				head = bCopy.LastPrompt
			}
			avail := w - ansi.StringWidth(left) - ansi.StringWidth(rightMeta) - 2
			if head != "" && avail >= 4 {
				left += "  " + ansi.Truncate(head, avail, "…")
			}
			pad := max(0, w-ansi.StringWidth(left)-ansi.StringWidth(rightMeta))
			return left + strings.Repeat(" ", pad) + rightMeta
		},
		search: strings.ToLower(searchText),
		id:     bCopy.EndID,
		active: bCopy.IsLeaf && bCopy.IsActive,
		isLeaf: bCopy.IsLeaf,
		load: func() (any, error) {
			var segTurns []query.TurnRow
			var loadErr error
			if bCopy.Prompts > 0 {
				tl, err := v.src.BranchTurns(v.ctx, ref, leafRef)
				if err != nil {
					loadErr = err
				} else if tl != nil {
					for _, tr := range sliceSegmentTurns(tl.Turns, ancPrompts, bCopy.Prompts, bCopy.ParentEndID == "") {
						if tr.Kind == "human" {
							segTurns = append(segTurns, tr)
						}
					}
				}
			}
			return branchPreviewData{row: bCopy, segmentTurns: segTurns}, loadErr
		},
		draw: func(v *viewer, data any, w int) string {
			p := data.(branchPreviewData)
			return v.capture(w, func(t render.Term) { t.BranchDetail(d, p.row, p.segmentTurns) })
		},
		copy: func(any) string {
			return query.ShortID(bCopy.EndID)
		},
		copyLabel: "entry id",
	}
}

func (v *viewer) branchTurnItem(s *screen, b query.BranchRow, tr query.TurnRow, turnPrefix string) item {
	ref := s.sessionRef
	bEnd := b.EndID
	leafRef := s.branchLeafRef[bEnd]
	if leafRef == "" {
		leafRef = bEnd
	}
	trCopy := tr

	return item{
		row: func(w int) string {
			cost := ""
			if c := trCopy.Total(); c > 0 {
				cost = " " + money(render.USD(c))
			}
			head := trCopy.Headline
			if head == "" && trCopy.Images > 0 {
				head = "(image)"
			}
			if tag := map[string]string{"task": "task ", "peer": "peer ", "other": "system ", "start": "start "}[trCopy.Kind]; tag != "" {
				head = tag + head
			}
			return dim(turnPrefix) + fmt.Sprintf("%3d ", trCopy.Seq) + dim(trCopy.At.In(v.loc).Format("01-02 15:04")) + cost + "  " + head
		},
		search:     strings.ToLower(trCopy.Prompt),
		id:         bEnd + ":" + fmt.Sprint(trCopy.Seq),
		dim:        trCopy.Kind != "human",
		isTurn:     true,
		turnSeq:    trCopy.Seq,
		parentID:   bEnd,
		transcript: true,
		load: func() (any, error) {
			ds, err := v.src.BranchTurnRange(v.ctx, ref, leafRef, trCopy.Seq, trCopy.Seq, true)
			if len(ds) == 0 {
				return nil, err
			}
			if err != nil && ds[0].Turn == nil {
				return ds[0], err
			}
			return ds[0], nil
		},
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
			return v.agentsScreen(ref, fmt.Sprintf("turn %d agents", trCopy.Seq), d.Agents, d.Runs)
		},
		copy: func(data any) string {
			_, rest := conv.SplitReminders(trCopy.Prompt)
			if d, ok := data.(*query.TurnDetail); ok && d.Turn != nil {
				if p := d.Turn.Prompt(); p != nil {
					_, rest = conv.SplitReminders(p.Text)
				}
			}
			return conv.PromptDisplay(rest)
		},
	}
}

func (v *viewer) toggleBranchExpand(s *screen, segID string, wantExpand *bool) tea.Cmd {
	d := s.branchDetail
	if d == nil {
		return nil
	}
	var seg *query.BranchRow
	for i := range d.Branches {
		if d.Branches[i].EndID == segID {
			seg = &d.Branches[i]
			break
		}
	}
	if seg == nil {
		return nil
	}
	next := !s.branchExpanded[segID]
	if wantExpand != nil {
		next = *wantExpand
	}
	if next == s.branchExpanded[segID] {
		return nil
	}
	if next {
		turns, err := v.ensureSegmentTurns(s, *seg)
		if err != nil {
			v.status = err.Error()
			return nil
		}
		if len(turns) == 0 {
			v.status = "no turns in this segment"
			return nil
		}
		s.branchExpanded[segID] = true
	} else {
		delete(s.branchExpanded, segID)
	}
	if err := v.refresh(s); err != nil {
		v.status = err.Error()
	}
	return v.sync()
}

// branchKey handles tree-specific shortcuts on branchesRole when the list has
// keyboard focus: enter/space/right/left inline expand & collapse, e/E expand
// or collapse all, o open isolated branch turns, v/F/L views, p parent fork,
// 0 active leaf, [ / ] step leaves (on segment rows), a toggle all turns.
func (v *viewer) branchKey(s *screen, k string) (tea.Cmd, bool) {
	if s.role != branchesRole || s.branchDetail == nil {
		return nil, false
	}
	d := s.branchDetail
	idx := s.list.selected()
	var it item
	if idx >= 0 {
		it = s.list.all[idx]
	}

	setMode := func(m branchViewMode) tea.Cmd {
		s.branchMode = m
		v.updateBranchesHint(s, d)
		if err := v.refresh(s); err != nil {
			v.status = err.Error()
		}
		return v.sync()
	}

	switch k {
	case "enter", "space":
		if idx < 0 || it.isTurn {
			return nil, false // turn rows use native ccli enter (focus) / space (page)
		}
		for _, b := range d.Branches {
			if b.EndID == it.id && b.Prompts == 0 {
				return nil, false
			}
		}
		return v.toggleBranchExpand(s, it.id, nil), true

	case "right", "l":
		if idx >= 0 && !it.isTurn && !s.branchExpanded[it.id] {
			for _, b := range d.Branches {
				if b.EndID == it.id && b.Prompts > 0 {
					yes := true
					return v.toggleBranchExpand(s, it.id, &yes), true
				}
			}
		}
		return nil, false // already expanded or on a turn -> focus preview

	case "left", "h":
		if idx >= 0 && it.isTurn {
			for i, row := range s.list.all {
				if row.id == it.parentID {
					s.list.selectIndex(i)
					return v.sync(), true
				}
			}
			return nil, true
		}
		if idx >= 0 && !it.isTurn && s.branchExpanded[it.id] {
			no := false
			return v.toggleBranchExpand(s, it.id, &no), true
		}
		return nil, false // collapsed segment -> native back

	case "o":
		if idx >= 0 && !it.isTurn {
			return v.openSoloBranch(s), true
		}
		return nil, false // turn rows use native o -> turn agents

	case "e":
		// Fetch each distinct descendant leafRef at most once instead of once
		// per segment, then slice every matching segment out of that list.
		loaded := map[string][]query.TurnRow{}
		for _, b := range d.Branches {
			if b.Prompts == 0 {
				continue
			}
			if s.branchMode == branchViewForks && b.Children <= 1 {
				continue
			}
			if s.branchMode == branchViewLeaves && !b.IsLeaf {
				continue
			}
			if turns, ok := s.branchTurns[b.EndID]; ok {
				if len(turns) > 0 {
					s.branchExpanded[b.EndID] = true
				}
				continue
			}
			target := s.branchLeafRef[b.EndID]
			if target == "" {
				target = b.EndID
			}
			all, ok := loaded[target]
			if !ok {
				tl, err := v.src.BranchTurns(v.ctx, s.sessionRef, target)
				if err != nil {
					v.status = err.Error()
					continue
				}
				all = tl.Turns
				loaded[target] = all
			}
			turns := sliceSegmentTurns(all, s.branchAncPrompts[b.EndID], b.Prompts, b.ParentEndID == "")
			s.branchTurns[b.EndID] = turns
			if len(turns) > 0 {
				s.branchExpanded[b.EndID] = true
			}
		}
		if err := v.refresh(s); err != nil {
			v.status = err.Error()
		}
		return v.sync(), true

	case "E":
		if idx >= 0 && it.isTurn {
			for i, row := range s.list.all {
				if row.id == it.parentID {
					s.list.selectIndex(i)
					break
				}
			}
		}
		clear(s.branchExpanded)
		if err := v.refresh(s); err != nil {
			v.status = err.Error()
		}
		return v.sync(), true

	case "v":
		next := (s.branchMode + 1) % 3
		return setMode(next), true

	case "F":
		if s.branchMode == branchViewForks {
			return setMode(branchViewGraph), true
		}
		return setMode(branchViewForks), true

	case "L":
		if s.branchMode == branchViewLeaves {
			return setMode(branchViewGraph), true
		}
		return setMode(branchViewLeaves), true

	case "a":
		v.allTurns = !v.allTurns
		if err := v.refresh(s); err != nil {
			v.status = err.Error()
		}
		return v.sync(), true

	case "0":
		for i, row := range s.list.all {
			if row.active {
				s.list.selectIndex(i)
				return v.sync(), true
			}
		}
		return nil, true

	case "p":
		if idx < 0 {
			return nil, true
		}
		curSegID := it.id
		if it.isTurn {
			curSegID = it.parentID
		}
		byID := make(map[string]query.BranchRow, len(d.Branches))
		for _, b := range d.Branches {
			byID[b.EndID] = b
		}
		cur, ok := byID[curSegID]
		if !ok {
			return nil, true
		}
		// From a turn inside a fork segment, jump to that fork segment first;
		// otherwise walk up to the nearest ancestor fork point.
		target := ""
		if it.isTurn && cur.Children > 1 {
			target = cur.EndID
		} else {
			if cur.ParentEndID == "" {
				v.status = "already at root segment"
				return nil, true
			}
			for pid := cur.ParentEndID; pid != ""; {
				p, ok := byID[pid]
				if !ok {
					break
				}
				if p.Children > 1 || p.ParentEndID == "" {
					target = p.EndID
					break
				}
				pid = p.ParentEndID
			}
		}
		if target == "" {
			return nil, true
		}
		if s.branchMode == branchViewLeaves {
			s.branchMode = branchViewGraph
			v.updateBranchesHint(s, d)
			if err := v.refresh(s); err != nil {
				v.status = err.Error()
			}
		}
		for i, row := range s.list.all {
			if row.id == target {
				s.list.selectIndex(i)
				break
			}
		}
		return v.sync(), true

	case "[", "]":
		// On an inline turn row, leave [ / ] to the native tool-call inspector.
		if idx >= 0 && it.isTurn {
			return nil, false
		}
		var leafPos []int
		for c, rowIdx := range s.list.shown {
			if s.list.all[rowIdx].isLeaf {
				leafPos = append(leafPos, c)
			}
		}
		if len(leafPos) == 0 {
			return nil, true
		}
		if k == "]" {
			next := leafPos[0]
			for _, pos := range leafPos {
				if pos > s.list.cursor {
					next = pos
					break
				}
			}
			s.list.cursor = next
		} else {
			prev := leafPos[len(leafPos)-1]
			for i := len(leafPos) - 1; i >= 0; i-- {
				if leafPos[i] < s.list.cursor {
					prev = leafPos[i]
					break
				}
			}
			s.list.cursor = prev
		}
		return v.sync(), true
	}

	return nil, false
}
