package render

import (
	"fmt"
	"strings"

	"github.com/lr00rl/ccli/internal/query"
)

// Branches prints the collapsed branch tree of a Pi session, standalone
// (`ccli tree <id>`) or inside `ccli show <id>`.
func (t Term) Branches(d *query.SessionDetail, standalone bool) {
	forks := 0
	for _, b := range d.Branches {
		if b.Children > 1 {
			forks++
		}
	}
	if standalone {
		ttl := strings.Join(strings.Fields(d.Title), " ")
		if ttl == "" {
			ttl = "(untitled)"
		}
		t.println(t.bold(fit(ttl, max(20, t.Width))))
		t.println(t.dim(fmt.Sprintf("%s · %s · %s · %s",
			query.ShortID(d.ID), d.Account, pluralLeaves(d.Leaves), plural(forks, "fork"))))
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
		t.println("  " + t.dim(fmt.Sprintf("%s · %s · %s",
			pluralLeaves(d.Leaves), plural(forks, "fork"), plural(len(d.Branches), "segment"))))
	}

	kids := map[string][]int{}
	var roots []int
	for i, b := range d.Branches {
		if b.ParentEndID == "" {
			roots = append(roots, i)
		} else {
			kids[b.ParentEndID] = append(kids[b.ParentEndID], i)
		}
	}

	var walk func(idx int, indent string, last, top bool)
	walk = func(idx int, indent string, last, top bool) {
		b := d.Branches[idx]
		conn, next := "", ""
		if !top {
			conn, next = "├─ ", "│  "
			if last {
				conn, next = "└─ ", "   "
			}
		}

		id := query.ShortID(b.EndID)
		switch {
		case b.IsLeaf && b.IsActive:
			id = t.paint(cLive, id+" ●")
		case b.IsActive:
			id = t.bold(id)
		default:
			id = t.dim(id)
		}

		prefix := "  " + indent + t.dim(conn) + id
		if b.IsLeaf {
			leafTag := fmt.Sprintf("#%d", b.LeafIndex)
			if b.IsActive {
				prefix += " " + t.accent(leafTag)
			} else {
				prefix += " " + t.dim(leafTag)
			}
		}
		if b.Label != "" {
			prefix += " " + t.tag(b.Label)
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
			walk(childIdx, indent+t.dim(next), j == len(cs)-1, false)
		}
	}

	for i, rootIdx := range roots {
		walk(rootIdx, "", i == len(roots)-1, len(roots) == 1)
	}

	ref := d.Account + ":" + query.ShortID(d.ID)
	hint := "ccli log " + ref + " --branch <id|label|#N> reads one branch · in pi: /br <id> switches to it"
	t.println("  " + t.dim(fit(hint, max(20, t.Width-2))))
}

// BranchDetail renders a single branch segment's summary for the TUI preview
// pane in the same calm style as Term.Session.
func (t Term) BranchDetail(d *query.SessionDetail, b query.BranchRow, segmentTurns []query.TurnRow) {
	role := "Segment"
	if b.IsLeaf {
		role = fmt.Sprintf("Branch #%d", b.LeafIndex)
	} else if b.Children > 1 {
		role = fmt.Sprintf("Fork (%d branches)", b.Children)
	}
	title := role + " · " + query.ShortID(b.EndID)
	if b.Label != "" {
		title += "  " + t.tag(b.Label)
	}
	t.println(t.bold(title))

	state := t.dim("off active path")
	switch {
	case b.IsLeaf && b.IsActive:
		state = t.paint(cLive, "● active leaf")
	case b.IsActive:
		state = t.accent("on active path")
	}

	byID := make(map[string]query.BranchRow, len(d.Branches))
	for _, x := range d.Branches {
		byID[x.EndID] = x
	}
	var chain []query.BranchRow
	seen := map[string]bool{}
	for cur, ok := b, true; ok && !seen[cur.EndID]; {
		seen[cur.EndID] = true
		chain = append(chain, cur)
		if cur.ParentEndID == "" {
			break
		}
		cur, ok = byID[cur.ParentEndID]
	}
	if len(chain) > 1 {
		var crumbs []string
		for i := len(chain) - 1; i >= 0; i-- {
			c := chain[i]
			name := query.ShortID(c.EndID)
			if c.Label != "" {
				name = c.Label
			}
			if i == 0 {
				crumbs = append(crumbs, t.accent(name))
			} else {
				crumbs = append(crumbs, t.dim(name))
			}
		}
		t.println(state + t.dim(" · ") + strings.Join(crumbs, t.dim(" › ")))
	} else {
		t.println(state)
	}

	t.println()
	kv := func(k, v string) { t.printf("  %-11s %s\n", t.dim(k), v) }
	kv("entries", query.ShortID(b.StartID)+" → "+query.ShortID(b.EndID))
	if b.ParentEndID != "" {
		kv("parent", query.ShortID(b.ParentEndID))
	}
	if !b.First.IsZero() {
		kv("time", fmt.Sprintf("%s → %s", b.First.In(t.Loc).Format("2006-01-02 15:04"), b.Last.In(t.Loc).Format("01-02 15:04")))
	}
	act := fmt.Sprintf("%s · %s · %s", plural(b.Prompts, "prompt"), pluralReplies(b.Replies), plural(b.ToolCalls, "tool call"))
	if b.Compactions > 0 {
		act += " · " + plural(b.Compactions, "compaction")
	}
	kv("activity", act)
	if b.Tokens.All() > 0 {
		kv("tokens", fmt.Sprintf("%s in · %s out · %s cache read · %s cache write",
			Num(b.Tokens.Input), Num(b.Tokens.Output), Num(b.Tokens.CacheRead), Num(b.Tokens.CacheWrite)))
	}
	if b.Cost > 0 {
		kv("native cost", t.money(USD(b.Cost)))
	}

	if b.Children > 1 {
		var children []query.BranchRow
		for _, x := range d.Branches {
			if x.ParentEndID == b.EndID {
				children = append(children, x)
			}
		}
		if len(children) > 0 {
			t.println()
			t.println(t.accent("Branches from here"))
			for i, c := range children {
				conn := "├─ "
				if i == len(children)-1 {
					conn = "└─ "
				}
				id := query.ShortID(c.EndID)
				if c.IsLeaf && c.IsActive {
					id = t.paint(cLive, id+" ●")
				} else if c.IsActive {
					id = t.bold(id)
				} else {
					id = t.dim(id)
				}
				extra := ""
				if c.IsLeaf {
					extra += " " + t.dim(fmt.Sprintf("#%d", c.LeafIndex))
				}
				if c.Label != "" {
					extra += " " + t.tag(c.Label)
				}
				head := c.FirstPrompt
				if head == "" {
					head = c.LastPrompt
				}
				suffix := "  " + t.dim(fmt.Sprintf("%dt", c.Prompts))
				prefix := "  " + t.dim(conn) + id + extra
				avail := max(10, t.Width-width(prefix)-width(suffix)-2)
				line := prefix
				if head != "" {
					line += "  " + fit(head, avail)
				}
				t.println(line + suffix)
			}
		}
	}

	if len(segmentTurns) > 0 {
		t.println()
		t.println(t.accent(fmt.Sprintf("Prompts in segment (%d)", len(segmentTurns))))
		shown := segmentTurns
		elided := 0
		if len(segmentTurns) > 8 {
			elided = len(segmentTurns) - 7
			shown = append(append([]query.TurnRow(nil), segmentTurns[:3]...), segmentTurns[len(segmentTurns)-4:]...)
		}
		for i, tr := range shown {
			if elided > 0 && i == 3 {
				t.println(t.dim(fmt.Sprintf("    … %d more turns (enter expands in the tree)", elided)))
			}
			head := tr.Headline
			if head == "" && tr.Images > 0 {
				head = "(image)"
			}
			prefix := fmt.Sprintf("  %4d  %s  ", tr.Seq, t.dim(tr.At.In(t.Loc).Format("01-02 15:04")))
			t.println(prefix + fit(head, max(12, t.Width-width(prefix)-1)))
		}
	} else {
		if b.FirstPrompt != "" {
			t.println()
			t.println(t.accent("First prompt"))
			t.println("  " + fit(b.FirstPrompt, max(20, t.Width-4)))
		}
		if b.LastPrompt != "" && b.LastPrompt != b.FirstPrompt {
			t.println()
			t.println(t.accent("Last prompt"))
			t.println("  " + fit(b.LastPrompt, max(20, t.Width-4)))
		}
	}

	ref := d.Account + ":" + query.ShortID(d.ID)
	t.println()
	t.println(t.dim("  enter expand turns in tree · b solo this branch · y copy id"))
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

func pluralReplies(n int) string {
	if n == 1 {
		return "1 reply"
	}
	return fmt.Sprintf("%d replies", n)
}
