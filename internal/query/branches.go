package query

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/pi"
	"github.com/lr00rl/ccli/internal/transcript"
)

// BranchRow is one collapsed segment of a tree-structured (Pi) session.
// Segments start at a root or a fork point's child and end at the next fork
// point or leaf.
type BranchRow struct {
	EndID       string    `json:"end_id"`
	StartID     string    `json:"start_id"`
	ParentEndID string    `json:"parent_end_id,omitempty"`
	IsLeaf      bool      `json:"is_leaf"`
	IsActive    bool      `json:"is_active"`
	LeafIndex   int       `json:"leaf_index,omitempty"` // 1-based among leaves
	Children    int       `json:"children,omitempty"`   // >1 means fork point
	Depth       int       `json:"depth"`
	Label       string    `json:"label,omitempty"`
	Prompts     int       `json:"prompts"`
	Replies     int       `json:"replies"`
	ToolCalls   int       `json:"tool_calls"`
	Compactions int       `json:"compactions,omitempty"`
	First       time.Time `json:"first,omitempty"`
	Last        time.Time `json:"last,omitempty"`
	FirstPrompt string    `json:"first_prompt,omitempty"`
	LastPrompt  string    `json:"last_prompt,omitempty"`
	Tokens      Tokens    `json:"tokens"`
	Cost        float64   `json:"cost,omitempty"`
}

// branchParsed caches one parsed Pi branch in memory when CacheSessions is on
// (used by `ccli view` so previewing individual turns does not re-parse a
// multi-megabyte JSONL on every cursor move).
type branchParsed struct {
	mtime int64
	size  int64
	res   transcript.Result
	turns []conv.Turn
	rows  []TurnRow
	files []FileInfo // branch-scoped copy of det.Files with branch-relative Turn placed
}

func (d *DB) fillBranches(ctx context.Context, det *SessionDetail) error {
	if det.Tool != account.Pi && det.Tool != account.Omp && det.Tool != account.StepCode {
		return nil
	}
	var mainID int64
	for _, f := range det.Files {
		if f.Kind == "main" {
			mainID = f.ID
			break
		}
	}
	if mainID == 0 {
		return nil
	}
	rows, err := d.sql().QueryContext(ctx, `SELECT end_id, start_id, parent_end_id, is_leaf, is_active, label,
		prompts, replies, tool_calls, compactions, first_ts, last_ts, first_prompt, last_prompt,
		input, output, cache_read, cache_write, cost
		FROM branches WHERE file_id = ? ORDER BY ord`, mainID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var out []BranchRow
	for rows.Next() {
		var b BranchRow
		var isLeaf, isActive int
		var first, last int64
		if err := rows.Scan(&b.EndID, &b.StartID, &b.ParentEndID, &isLeaf, &isActive, &b.Label,
			&b.Prompts, &b.Replies, &b.ToolCalls, &b.Compactions, &first, &last, &b.FirstPrompt, &b.LastPrompt,
			&b.Tokens.Input, &b.Tokens.Output, &b.Tokens.CacheRead, &b.Tokens.CacheWrite, &b.Cost); err != nil {
			return err
		}
		b.IsLeaf = isLeaf != 0
		b.IsActive = isActive != 0
		b.First, b.Last = ms(first), ms(last)
		b.FirstPrompt = conv.Printable(b.FirstPrompt)
		b.LastPrompt = conv.Printable(b.LastPrompt)
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(out) == 0 {
		return nil
	}
	byID := make(map[string]*BranchRow, len(out))
	for i := range out {
		byID[out[i].EndID] = &out[i]
	}
	leafNum := 0
	for i := range out {
		b := &out[i]
		if b.IsLeaf {
			leafNum++
			b.LeafIndex = leafNum
		}
		if b.ParentEndID != "" {
			if p := byID[b.ParentEndID]; p != nil {
				p.Children++
				b.Depth = p.Depth + 1
			}
		}
	}
	det.Branches = out
	if det.Leaves == 0 && leafNum > 0 {
		det.Leaves = leafNum
	}
	return nil
}

// ResolveBranch resolves a user-supplied branch specifier (#N leaf index,
// label, exact entry id, or unique entry id prefix) for a Pi session.
func (d *DB) ResolveBranch(ctx context.Context, ref, branchRef string) (string, *BranchRow, error) {
	det, err := d.Session(ctx, ref)
	if err != nil {
		return "", nil, err
	}
	return resolveBranchIn(det, branchRef)
}

func resolveBranchIn(det *SessionDetail, branchRef string) (string, *BranchRow, error) {
	if det.Tool != account.Pi && det.Tool != account.Omp && det.Tool != account.StepCode {
		return "", nil, fmt.Errorf("--branch is supported for pi, omp and stepcode sessions only (%s is %s)", ShortID(det.ID), det.Tool)
	}
	q := strings.TrimSpace(branchRef)
	if q == "" {
		return "", nil, nil
	}
	// #N 1-based leaf index
	if strings.HasPrefix(q, "#") {
		idx, err := strconv.Atoi(strings.TrimPrefix(q, "#"))
		if err != nil || idx <= 0 {
			return "", nil, fmt.Errorf("branch %q: expected #<leaf number>", q)
		}
		for i := range det.Branches {
			if det.Branches[i].LeafIndex == idx {
				b := det.Branches[i]
				return b.EndID, &b, nil
			}
		}
		return "", nil, fmt.Errorf("session %s has no leaf #%d (it has %d leaves)", ShortID(det.ID), idx, det.Leaves)
	}
	// Exact end_id or start_id
	for i := range det.Branches {
		if det.Branches[i].EndID == q || det.Branches[i].StartID == q {
			b := det.Branches[i]
			return q, &b, nil
		}
	}
	// Exact label (case-sensitive then case-insensitive)
	var labelHits []BranchRow
	for _, b := range det.Branches {
		if b.Label != "" && b.Label == q {
			labelHits = append(labelHits, b)
		}
	}
	if len(labelHits) == 0 {
		for _, b := range det.Branches {
			if b.Label != "" && strings.EqualFold(b.Label, q) {
				labelHits = append(labelHits, b)
			}
		}
	}
	if len(labelHits) == 1 {
		b := labelHits[0]
		return b.EndID, &b, nil
	}
	if len(labelHits) > 1 {
		return "", nil, fmt.Errorf("branch label %q matches %d branches; pass an entry id instead", q, len(labelHits))
	}
	// Unique prefix of a branch endpoint (EndID first, then StartID)
	lower := strings.ToLower(q)
	if len(lower) >= 3 {
		var endHits []BranchRow
		for _, b := range det.Branches {
			if strings.HasPrefix(strings.ToLower(b.EndID), lower) {
				endHits = append(endHits, b)
			}
		}
		if len(endHits) == 1 {
			b := endHits[0]
			return b.EndID, &b, nil
		}
		if len(endHits) > 1 {
			var ids []string
			for _, h := range endHits {
				ids = append(ids, ShortID(h.EndID))
			}
			return "", nil, fmt.Errorf("branch prefix %q is ambiguous (%s)", q, strings.Join(ids, ", "))
		}
		var startHits []BranchRow
		for _, b := range det.Branches {
			if strings.HasPrefix(strings.ToLower(b.StartID), lower) {
				startHits = append(startHits, b)
			}
		}
		if len(startHits) == 1 {
			b := startHits[0]
			return b.StartID, &b, nil
		}
		if len(startHits) > 1 {
			var ids []string
			for _, h := range startHits {
				ids = append(ids, ShortID(h.StartID))
			}
			return "", nil, fmt.Errorf("branch prefix %q is ambiguous (%s)", q, strings.Join(ids, ", "))
		}
	}
	// Fall back to passing raw exact entry id directly to pi.ReadBranch (supports
	// any non-endpoint entry id inside the JSONL tree).
	return q, nil, nil
}

func (d *DB) loadBranch(ctx context.Context, ref, branchRef string) (*SessionDetail, string, *BranchRow, *branchParsed, error) {
	det, err := d.Session(ctx, ref)
	if err != nil {
		return nil, "", nil, nil, err
	}
	targetID, branch, err := resolveBranchIn(det, branchRef)
	if err != nil {
		return nil, "", nil, nil, err
	}
	main := mainFile(det)
	if main == nil {
		return nil, "", nil, nil, fmt.Errorf("session %s has no main transcript", ShortID(det.ID))
	}
	if main.Missing {
		return nil, "", nil, nil, ErrNoTranscript
	}

	var mtime, size int64
	if st, err := os.Stat(main.Path); err == nil {
		mtime, size = st.ModTime().UnixNano(), st.Size()
	}

	cacheKey := main.Path + "\x00" + targetID
	if d.branchCache != nil {
		d.cacheMu.Lock()
		cached := d.branchCache[cacheKey]
		d.cacheMu.Unlock()
		if cached != nil && cached.mtime == mtime && cached.size == size {
			return det, targetID, branch, cached, nil
		}
	}

	res, convTurns, err := pi.ReadBranch(main.Path, targetID)
	if err != nil {
		return nil, "", nil, nil, err
	}
	rows, files := buildBranchTurnsAndAgents(det, res)
	parsed := &branchParsed{
		mtime: mtime,
		size:  size,
		res:   res,
		turns: convTurns,
		rows:  rows,
		files: files,
	}

	if d.branchCache != nil {
		d.cacheMu.Lock()
		d.branchCache[cacheKey] = parsed
		d.cacheMu.Unlock()
	}
	return det, targetID, branch, parsed, nil
}

// BranchTurns lists every turn along a specific branch of a Pi session.
// When branchRef is empty it delegates to Turns.
func (d *DB) BranchTurns(ctx context.Context, ref, branchRef string) (*TurnList, error) {
	if strings.TrimSpace(branchRef) == "" {
		return d.Turns(ctx, ref)
	}
	det, targetID, branch, parsed, err := d.loadBranch(ctx, ref, branchRef)
	if err != nil {
		return nil, err
	}
	main := mainFile(det)
	rows := append([]TurnRow(nil), parsed.rows...)
	l := &TurnList{
		Session:     det.SessionRow,
		Path:        main.Path,
		Missing:     main.Missing,
		Turns:       rows,
		BranchID:    targetID,
		BranchLabel: branchLabelOf(branch),
	}
	if err := d.markCopied(ctx, l); err != nil {
		return nil, err
	}
	return l, nil
}

// BranchTurnRange reads turns from through to along a specific branch of a Pi
// session. When branchRef is empty it delegates to TurnRange.
func (d *DB) BranchTurnRange(ctx context.Context, ref, branchRef string, from, to int, all bool) ([]*TurnDetail, error) {
	if strings.TrimSpace(branchRef) == "" {
		return d.TurnRange(ctx, ref, from, to, all)
	}
	det, targetID, branch, parsed, err := d.loadBranch(ctx, ref, branchRef)
	if err != nil {
		return nil, err
	}
	rows := parsed.rows
	if len(rows) == 0 {
		return nil, fmt.Errorf("branch %s of session %s has no turns", ShortID(targetID), ShortID(det.ID))
	}
	first, last := len(rows)-1, len(rows)-1
	if from >= 0 {
		if first = turnIndex(rows, from); first < 0 {
			return nil, fmt.Errorf("branch %s has no turn %d (turns run %d to %d)", ShortID(targetID), from, rows[0].Seq, rows[len(rows)-1].Seq)
		}
		last = sort.Search(len(rows), func(i int) bool { return rows[i].Seq > to }) - 1
		if last < first {
			return nil, fmt.Errorf("turns %d to %d: the range is empty", from, to)
		}
	}
	bLabel := branchLabelOf(branch)
	var out []*TurnDetail
	for i := first; i <= last; i++ {
		row := rows[i]
		if i != first && !all && row.Kind != "human" {
			continue
		}
		td := &TurnDetail{
			Session:     det.SessionRow,
			Row:         row,
			Prev:        -1,
			Next:        -1,
			BranchID:    targetID,
			BranchLabel: bLabel,
		}
		for j := i - 1; j >= 0; j-- {
			if all || rows[j].Kind == "human" {
				td.Prev = rows[j].Seq
				break
			}
		}
		for j := i + 1; j < len(rows); j++ {
			if all || rows[j].Kind == "human" {
				td.Next = rows[j].Seq
				break
			}
		}
		td.Agents = agentTree(parsed.files, func(f FileInfo) bool { return f.Kind == "subagent" && f.Turn == row.Seq })
		td.Turn = pi.FindTurn(parsed.turns, row.Offset, row.Seq)
		out = append(out, td)
	}
	return out, nil
}

func mainFile(det *SessionDetail) *FileInfo {
	for i := range det.Files {
		if det.Files[i].Kind == "main" {
			return &det.Files[i]
		}
	}
	return nil
}

func branchLabelOf(b *BranchRow) string {
	if b == nil {
		return ""
	}
	return b.Label
}

// buildBranchTurnsAndAgents converts the branch-scoped parse result into
// TurnRows and places any subagent files spawned by turns on this branch
// (matched via the pi-subagents run UUID in res.Spawns/res.Targets) so agent
// trees and AgentCost stay accurate on alternate branches without mutating
// det.Files.
func buildBranchTurnsAndAgents(det *SessionDetail, res transcript.Result) ([]TurnRow, []FileInfo) {
	type agg struct {
		n    int
		tok  Tokens
		cost float64
	}
	byTurn := map[int]*agg{}
	for _, r := range res.Responses {
		if r.Turn <= 0 || r.Marker {
			continue
		}
		a := byTurn[r.Turn]
		if a == nil {
			a = &agg{}
			byTurn[r.Turn] = a
		}
		a.n++
		a.tok.Input += r.Usage.Input
		a.tok.Output += r.Usage.Output
		a.tok.CacheRead += r.Usage.CacheRead
		a.tok.CacheWrite += r.Usage.Cache5m + r.Usage.Cache1h
		if r.HasCost {
			a.cost += r.Cost
		}
	}
	rows := make([]TurnRow, 0, len(res.Turns))
	for _, t := range res.Turns {
		tr := TurnRow{
			Seq:    t.Seq,
			Kind:   t.Kind,
			At:     ms(t.TS),
			End:    ms(t.TS),
			Prompt: conv.Printable(t.Text),
			Chars:  t.Chars,
			Images: t.Images,
			Offset: t.Offset,
		}
		tr.Headline = conv.Headline(tr.Prompt)
		if st := res.TurnStats[t.Seq]; st != nil {
			tr.ToolCalls = st.ToolCalls
			tr.Agents = st.Agents
			tr.DurationMS = st.ActiveMS
			if st.LastTS > 0 {
				tr.End = ms(st.LastTS)
			}
		}
		if a := byTurn[t.Seq]; a != nil {
			tr.Responses = a.n
			tr.Tokens = a.tok
			tr.Cost = a.cost
		}
		rows = append(rows, tr)
	}

	// Map each subagent run UUID spawned on this branch to its branch-relative
	// turn seq. Only subagents explicitly referenced on this branch are attached,
	// so subagents from sibling branches do not bleed into this branch.
	spawnTurn := map[string]int{}
	for _, sp := range res.Spawns {
		if sp.Turn > 0 && sp.ToolUseID != "" {
			spawnTurn[sp.ToolUseID] = sp.Turn
			if target := res.Targets[sp.ToolUseID]; target != "" {
				spawnTurn[target] = sp.Turn
			}
		}
	}
	files := make([]FileInfo, len(det.Files))
	copy(files, det.Files)
	for i := range files {
		f := &files[i]
		f.Turn = 0
		if f.Kind == "main" {
			continue
		}
		if turn := spawnTurn[f.ToolUseID]; turn > 0 {
			f.Turn = turn
		} else if turn := spawnTurn[f.AgentID]; turn > 0 {
			f.Turn = turn
		}
		if f.Turn > 0 {
			if idx := turnIndex(rows, f.Turn); idx >= 0 {
				rows[idx].AgentCost += f.Cost
			}
		}
	}
	return rows, files
}
