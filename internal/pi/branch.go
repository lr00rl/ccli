package pi

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/transcript"
)

// uuidRe matches standard UUIDs embedded in pi-subagents tool results so a
// subagent run directory id can be tied back to its exact spawning turn.
var uuidRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// yagni: hardcoded small bilingual set for skipping one-word continuation prompts
// when deriving fallback branch headlines; user-defined Pi labels always win.
var lowSignalPrompts = map[string]bool{
	"继续": true, "继续吧": true, "继续做": true, "继续推进": true,
	"好的": true, "好": true, "好的继续": true, "可以": true, "行": true, "嗯": true,
	"ok": true, "okay": true, "yes": true, "y": true, "go on": true, "continue": true, "proceed": true,
}

// ReadBranch reads the conversation along the path ending at targetID
// (which may be a leaf, a fork point, or any entry id inside the session)
// and returns both the parsed summary and the turns for viewing/exporting.
// An empty targetID reads the current active branch, matching ReadRange.
func ReadBranch(path, targetID string) (transcript.Result, []conv.Turn, error) {
	f, err := os.Open(path)
	if err != nil {
		return transcript.Result{}, nil, err
	}
	defer f.Close()
	return readAt(f, "", 0, targetID, true)
}

// resolveLabels walks the entries in file order and returns the effective
// label map (target entry id -> label), matching Pi SessionManager._buildIndex.
func resolveLabels(tree []rec) map[string]string {
	labels := map[string]string{}
	for _, rc := range tree {
		if rc.kind != "label" || rc.targetID == "" {
			continue
		}
		if rc.label != "" {
			labels[rc.targetID] = rc.label
		} else {
			delete(labels, rc.targetID)
		}
	}
	return labels
}

// activeLeafIndex returns the tree index of the current leaf, matching Pi's
// SessionManager._buildIndex (the last entry in file order with an id). If
// targetID is non-empty, returns that entry's index instead (or -1 if absent).
func activeLeafIndex(tree []rec, targetID string) (int, map[string]int) {
	idx := map[string]int{}
	for i, rc := range tree {
		if rc.id != "" {
			idx[rc.id] = i
		}
	}
	if targetID != "" {
		if i, ok := idx[targetID]; ok {
			return i, idx
		}
		return -1, idx
	}
	// Pi sets leafId to the last non-session entry in the file; fall back to
	// scanning backwards for the last entry carrying an id.
	for i := len(tree) - 1; i >= 0; i-- {
		if tree[i].id != "" {
			return i, idx
		}
	}
	return -1, idx
}

// activePath marks every tree index on the path from targetID (or the file's
// active leaf when targetID is empty) back to its root.
func activePath(tree []rec, targetID string) (map[int]bool, error) {
	leaf, idx := activeLeafIndex(tree, targetID)
	if targetID != "" && leaf < 0 {
		return nil, fmt.Errorf("branch entry %q not found in session", targetID)
	}
	active := map[int]bool{}
	if leaf < 0 {
		for i := range tree {
			active[i] = true
		}
		return active, nil
	}
	for i := leaf; i >= 0; {
		if active[i] {
			break
		}
		active[i] = true
		j, ok := idx[tree[i].parent]
		if !ok {
			break
		}
		i = j
	}
	return active, nil
}

// buildBranches collapses the entry tree into linear segments between roots,
// fork points (>1 child), and leaves, returning the segments in deterministic
// pre-order plus the total leaf count.
func buildBranches(tree []rec, active map[int]bool, labels map[string]string) ([]transcript.Branch, int) {
	idx := map[string]int{}
	for i, rc := range tree {
		if rc.id != "" {
			idx[rc.id] = i
		}
	}
	children := make([][]int, len(tree))
	var roots []int
	for i, rc := range tree {
		if rc.id == "" {
			continue
		}
		if rc.parent != "" && rc.parent != rc.id {
			if p, ok := idx[rc.parent]; ok {
				children[p] = append(children[p], i)
				continue
			}
		}
		roots = append(roots, i)
	}
	// Sort children chronologically (oldest first, matching Pi's getTree).
	for i := range children {
		if len(children[i]) > 1 {
			sort.SliceStable(children[i], func(a, b int) bool {
				return tree[children[i][a]].ts < tree[children[i][b]].ts
			})
		}
	}
	if len(roots) > 1 {
		sort.SliceStable(roots, func(a, b int) bool {
			return tree[roots[a]].ts < tree[roots[b]].ts
		})
	}

	type task struct {
		start       int
		parentEndID string
	}
	stack := make([]task, 0, len(roots))
	for i := len(roots) - 1; i >= 0; i-- {
		stack = append(stack, task{start: roots[i]})
	}

	var out []transcript.Branch
	leaves := 0
	for len(stack) > 0 {
		t := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		var chain []int
		cur := t.start
		seen := map[int]bool{}
		for !seen[cur] {
			seen[cur] = true
			chain = append(chain, cur)
			if len(children[cur]) != 1 {
				break
			}
			cur = children[cur][0]
		}
		endIdx := chain[len(chain)-1]
		kids := children[endIdx]
		isLeaf := len(kids) == 0
		if isLeaf {
			leaves++
		}

		b := transcript.Branch{
			EndID:       tree[endIdx].id,
			StartID:     tree[t.start].id,
			ParentEndID: t.parentEndID,
			IsLeaf:      isLeaf,
			IsActive:    active[endIdx],
		}

		var bestPrompt, firstPrompt, lastPrompt, firstReply, branchSum string
		var fallbackLabel string
		semanticEnd := tree[endIdx].id
		for _, ci := range chain {
			rc := tree[ci]
			if rc.ts > 0 {
				if b.FirstTS == 0 || rc.ts < b.FirstTS {
					b.FirstTS = rc.ts
				}
				if rc.ts > b.LastTS {
					b.LastTS = rc.ts
				}
			}
			if !isMetaRec(rc) {
				semanticEnd = rc.id
			}
			if lbl := labels[rc.id]; lbl != "" {
				fallbackLabel = lbl
			}
			if rc.usage != nil {
				c1 := rc.usage.c1
				if c1 > rc.usage.cw {
					c1 = rc.usage.cw
				}
				b.Usage.Input += rc.usage.in
				b.Usage.Output += rc.usage.out
				b.Usage.CacheRead += rc.usage.cr
				b.Usage.Cache5m += rc.usage.cw - c1
				b.Usage.Cache1h += c1
				if rc.usage.hasCost {
					b.Cost += rc.usage.cost
				}
			}
			switch rc.kind {
			case "compaction":
				b.Compactions++
			case "branch_summary":
				if branchSum == "" && rc.summary != "" {
					branchSum = cleanPromptLine(rc.summary, 160)
				}
			case "message":
				switch rc.role {
				case "user":
					b.Prompts++
					head := cleanPromptLine(rc.text, 160)
					if head == "" && rc.images > 0 {
						head = "(image)"
					}
					if firstPrompt == "" {
						firstPrompt = head
					}
					lastPrompt = head
					if bestPrompt == "" && !isLowSignalPrompt(rc.text) {
						bestPrompt = head
					}
				case "assistant":
					b.Replies++
					b.ToolCalls += len(rc.tools)
					if firstReply == "" && rc.text != "" {
						firstReply = cleanPromptLine(rc.text, 120)
					}
				}
			}
		}

		switch {
		case labels[b.EndID] != "":
			b.Label = labels[b.EndID]
		case labels[semanticEnd] != "":
			b.Label = labels[semanticEnd]
		case fallbackLabel != "":
			b.Label = fallbackLabel
		}

		// Pick the most informative first-prompt preview: skip low-signal
		// prompts like "继续" or pure box-drawing lines when a better prompt or
		// assistant reply is available inside the same segment.
		switch {
		case bestPrompt != "":
			b.FirstPrompt = bestPrompt
		case firstPrompt != "" && firstReply != "":
			b.FirstPrompt = clipLine(firstPrompt+" -> "+firstReply, 160)
		case firstPrompt != "":
			b.FirstPrompt = firstPrompt
		case branchSum != "":
			b.FirstPrompt = "[branch] " + branchSum
		case firstReply != "":
			b.FirstPrompt = firstReply
		}
		b.LastPrompt = lastPrompt

		out = append(out, b)

		for i := len(kids) - 1; i >= 0; i-- {
			stack = append(stack, task{start: kids[i], parentEndID: b.EndID})
		}
	}
	return out, leaves
}

func isMetaRec(rc rec) bool {
	switch rc.kind {
	case "label", "model_change", "thinking_level_change", "session_info", "usage", "custom", "context_edit":
		return true
	case "message":
		return rc.role == "system"
	}
	return false
}

func isBorderText(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	border, nonSpace := 0, 0
	for _, r := range s {
		if r == ' ' || r == '\t' {
			continue
		}
		nonSpace++
		if strings.ContainsRune("─━═┼├┤┬┴┌┐└┘│┃|+-=_*~`<>", r) {
			border++
		}
	}
	return nonSpace > 0 && border*100/nonSpace >= 65
}

func cleanPromptLine(raw string, maxRunes int) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || isBorderText(line) {
			continue
		}
		return clipLine(line, maxRunes)
	}
	return clipLine(raw, maxRunes)
}

func isLowSignalPrompt(raw string) bool {
	h := strings.ToLower(cleanPromptLine(raw, 120))
	h = strings.TrimRight(h, ".!?。！？,，:： ")
	if h == "" {
		return true
	}
	if lowSignalPrompts[h] {
		return true
	}
	return isBorderText(h)
}

// extractSubagentRunIDs pulls distinct UUIDs from a pi subagent toolResult so
// ccli can link pi-subagents run directories back to their spawning turn.
func extractSubagentRunIDs(text string) []string {
	matches := uuidRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		k := strings.ToLower(m)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	return out
}

// clampRunes keeps at most n runes.
func clampRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
