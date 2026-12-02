package render

import (
	"fmt"
	"strings"

	"github.com/lr00rl/ccli/internal/query"
)

// Branches prints the collapsed branch tree of a Pi session, standalone
// (`ccli tree <id>`) or inside `ccli show <id>`.
func (t Term) Branches(d *query.SessionDetail, standalone bool) {
	if standalone {
		ttl := strings.Join(strings.Fields(d.Title), " ")
		if ttl == "" {
			ttl = "(untitled)"
		}
		t.println(t.bold(fit(ttl, max(20, t.Width))))
		t.println(t.dim(fmt.Sprintf("%s · %s · %d leaves", query.ShortID(d.ID), d.Account, d.Leaves)))
		t.println()
	}
	if len(d.Branches) == 0 {
		if standalone {
			t.println(t.dim("no branch tree recorded for this session (Pi sessions only)"))
		}
		return
	}
	if !standalone {
		t.println()
		t.println(t.accent("Branches"))
	}

	forks := 0
	for _, b := range d.Branches {
		if b.Children > 1 {
			forks++
		}
	}
	t.println("  " + t.dim(fmt.Sprintf("%s · %s · %s",
		pluralLeaves(d.Leaves), plural(forks, "fork"), plural(len(d.Branches), "segment"))))

	// Index children per parent so we can draw accurate tree connectors.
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

		mark := " "
		if b.IsLeaf && b.IsActive {
			mark = t.paint(cLive, "●")
		} else if b.IsActive {
			mark = t.accent("○")
		}

		role := "S"
		if b.IsLeaf {
			role = fmt.Sprintf("L%d", b.LeafIndex)
			if b.IsActive {
				role = t.paint(cLive, role)
			} else {
				role = t.dim(role)
			}
		} else if b.Children > 1 {
			role = t.warn(fmt.Sprintf("F×%d", b.Children))
		}

		id := query.ShortID(b.EndID)
		if b.IsActive {
			id = t.bold(id)
		}

		var meta []string
		meta = append(meta, fmt.Sprintf("%dt", b.Prompts))
		if b.Compactions > 0 {
			meta = append(meta, fmt.Sprintf("%dc", b.Compactions))
		}
		if b.Cost > 0 {
			meta = append(meta, USD(b.Cost))
		}
		if !b.Last.IsZero() {
			meta = append(meta, b.Last.In(t.Loc).Format("01-02 15:04"))
		}

		prefix := fmt.Sprintf("  %s %s%s %s", mark, t.dim(guides+conn), role, id)
		if b.Label != "" {
			prefix += " " + t.tag(b.Label)
		}
		suffix := "  " + t.dim(strings.Join(meta, " · "))

		head := b.FirstPrompt
		if head == "" {
			head = b.LastPrompt
		}
		avail := t.Width - width(prefix) - width(suffix) - 2
		line := prefix
		if head != "" && avail >= 4 {
			line += "  " + fit(head, avail)
		}
		line += suffix
		t.println(line)

		cs := kids[b.EndID]
		for j, childIdx := range cs {
			walk(childIdx, nextGuides, j == len(cs)-1, false)
		}
	}

	for i, rootIdx := range roots {
		walk(rootIdx, "", i == len(roots)-1, len(roots) == 1)
	}

	ref := d.Account + ":" + query.ShortID(d.ID)
	hint := "ccli log " + ref + " --branch <id|label|#N> reads one branch · in pi: /br <id> switches to it"
	t.println("  " + t.dim(fit(hint, max(20, t.Width-2))))
}

// BranchDetail renders a single branch segment's summary for the TUI preview pane.
func (t Term) BranchDetail(d *query.SessionDetail, b query.BranchRow) {
	role := "Segment"
	if b.IsLeaf {
		role = fmt.Sprintf("Leaf #%d", b.LeafIndex)
	} else if b.Children > 1 {
		role = fmt.Sprintf("Fork point (%d branches)", b.Children)
	}
	title := role + " · " + query.ShortID(b.EndID)
	if b.Label != "" {
		title += " [" + b.Label + "]"
	}
	t.println(t.bold(title))
	if b.IsActive {
		if b.IsLeaf {
			t.println(t.paint(cLive, "active leaf"))
		} else {
			t.println(t.accent("on active path"))
		}
	}
	t.println()
	kv := func(k, v string) { t.printf("  %-11s %s\n", t.dim(k), v) }
	kv("range", query.ShortID(b.StartID)+" → "+query.ShortID(b.EndID))
	if b.ParentEndID != "" {
		kv("parent", query.ShortID(b.ParentEndID))
	}
	if !b.First.IsZero() {
		kv("time", fmt.Sprintf("%s → %s", b.First.In(t.Loc).Format("2006-01-02 15:04"), b.Last.In(t.Loc).Format("01-02 15:04")))
	}
	kv("activity", fmt.Sprintf("%s · %s · %s", plural(b.Prompts, "prompt"), plural(b.Replies, "reply"), plural(b.ToolCalls, "tool call")))
	if b.Compactions > 0 {
		kv("compactions", fmt.Sprint(b.Compactions))
	}
	if b.Tokens.All() > 0 {
		kv("tokens", fmt.Sprintf("%s in · %s out · %s cache read · %s cache write",
			Num(b.Tokens.Input), Num(b.Tokens.Output), Num(b.Tokens.CacheRead), Num(b.Tokens.CacheWrite)))
	}
	if b.Cost > 0 {
		kv("native cost", t.money(USD(b.Cost)))
	}
	if b.FirstPrompt != "" {
		t.println()
		t.println(t.accent("First prompt in segment"))
		t.println("  " + fit(b.FirstPrompt, max(20, t.Width-4)))
	}
	if b.LastPrompt != "" && b.LastPrompt != b.FirstPrompt {
		t.println()
		t.println(t.accent("Last prompt in segment"))
		t.println("  " + fit(b.LastPrompt, max(20, t.Width-4)))
	}
	ref := d.Account + ":" + query.ShortID(d.ID)
	t.println()
	t.println(t.dim("  enter opens this branch's turns · y copies entry id"))
	t.println(t.dim("  cli: ccli log " + ref + " --branch " + query.ShortID(b.EndID)))
	t.println(t.dim("  pi:  /br " + query.ShortID(b.EndID)))
}

func hasBranchLabels(bs []query.BranchRow) bool {
	for _, b := range bs {
		if b.Label != "" {
			return true
		}
	}
	return false
}

func pluralLeaves(n int) string {
	if n == 1 {
		return "1 leaf"
	}
	return fmt.Sprintf("%d leaves", n)
}
