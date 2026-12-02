package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/render"
)

// openBranchesScreen handles the B key from sessionsRole or turnsRole.
func (v *viewer) openBranchesScreen(s *screen) tea.Cmd {
	var ref string
	switch s.role {
	case sessionsRole:
		idx := s.list.selected()
		if idx < 0 {
			return nil
		}
		ref = s.list.all[idx].id
	case turnsRole:
		ref = s.sessionRef
	default:
		return nil
	}
	if ref == "" {
		return nil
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
	return v.push(v.branchesScreen(ref, d))
}

// branchesScreen lists the collapsed branch segments of a Pi session; Enter
// opens the selected branch's turns screen and y copies its 8-char entry id.
func (v *viewer) branchesScreen(ref string, d *query.SessionDetail) *screen {
	title := d.Title
	if title == "" {
		title = query.ShortID(d.ID)
	}
	s := newScreen(title+" · branches", branchesRole)
	s.sessionRef = ref

	kids := map[string][]int{}
	var roots []int
	for i, b := range d.Branches {
		if b.ParentEndID == "" {
			roots = append(roots, i)
		} else {
			kids[b.ParentEndID] = append(kids[b.ParentEndID], i)
		}
	}

	var items []item
	activeIdx := -1
	var walk func(idx int, guides string, last, top bool)
	walk = func(idx int, guides string, last, top bool) {
		b := d.Branches[idx]
		conn := ""
		nextGuides := guides
		if !top {
			if last {
				conn = "└─ "
				nextGuides = guides + "   "
			} else {
				conn = "├─ "
				nextGuides = guides + "│  "
			}
		}
		prefix := guides + conn
		if b.IsLeaf && b.IsActive {
			activeIdx = len(items)
		}
		items = append(items, v.branchItem(ref, d, b, prefix))
		cs := kids[b.EndID]
		for j, childIdx := range cs {
			walk(childIdx, nextGuides, j == len(cs)-1, false)
		}
	}
	for i, rootIdx := range roots {
		walk(rootIdx, "", i == len(roots)-1, len(roots) == 1)
	}

	s.list.set(items)
	if activeIdx >= 0 && activeIdx < len(s.list.shown) {
		s.list.cursor = activeIdx
	}
	leaves := fmt.Sprintf("%d leaves", d.Leaves)
	if d.Leaves == 1 {
		leaves = "1 leaf"
	}
	s.hint = fmt.Sprintf("%s · %s", leaves, render.Plural(len(d.Branches), "segment"))
	return s
}

func (v *viewer) branchItem(ref string, d *query.SessionDetail, b query.BranchRow, prefix string) item {
	return item{
		row: func(w int) string {
			mark := " "
			if b.IsLeaf && b.IsActive {
				mark = paint("38;5;203", "●")
			} else if b.IsActive {
				mark = accent("○")
			}
			role := "S"
			if b.IsLeaf {
				role = fmt.Sprintf("L%d", b.LeafIndex)
			} else if b.Children > 1 {
				role = fmt.Sprintf("F×%d", b.Children)
			}
			id := query.ShortID(b.EndID)
			line := mark + " " + dim(prefix) + dim(role) + " " + id
			if b.Label != "" {
				line += " " + tagged(b.Label)
			}
			line += dim(fmt.Sprintf(" %dt", b.Prompts))
			head := b.FirstPrompt
			if head == "" {
				head = b.LastPrompt
			}
			if head != "" {
				line += " " + head
			}
			return line
		},
		search: strings.ToLower(b.EndID + " " + b.StartID + " " + b.Label + " " + b.FirstPrompt + " " + b.LastPrompt),
		id:     b.EndID,
		load: func() (any, error) {
			return b, nil
		},
		draw: func(v *viewer, data any, w int) string {
			return v.capture(w, func(t render.Term) { t.BranchDetail(d, data.(query.BranchRow)) })
		},
		open: func(any) *screen {
			scr, err := v.turnsScreenBranch(ref, b.EndID)
			if err != nil {
				v.status = err.Error()
				return nil
			}
			return scr
		},
		copy: func(any) string {
			return query.ShortID(b.EndID)
		},
	}
}
