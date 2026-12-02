package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/query"
)

type branchSrc struct {
	fakeSrc
	det *query.SessionDetail
}

func (s *branchSrc) Sessions(context.Context, query.Filter) (query.SessionPage, error) {
	return query.SessionPage{Sessions: []query.SessionRow{s.det.SessionRow}, Matched: 1}, nil
}

func (s *branchSrc) Session(context.Context, string) (*query.SessionDetail, error) {
	return s.det, nil
}

func (s *branchSrc) Turns(context.Context, string) (*query.TurnList, error) {
	return s.BranchTurns(context.Background(), "", "b2222222")
}

func (s *branchSrc) BranchTurns(_ context.Context, _ string, branchRef string) (*query.TurnList, error) {
	now := time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	turns := []query.TurnRow{
		{Seq: 1, Kind: "human", At: now.Add(-5 * time.Hour), Prompt: "Start migration", Headline: "Start migration", Cost: 0.05},
		{Seq: 2, Kind: "human", At: now.Add(-4 * time.Hour), Prompt: "Drafted plan", Headline: "Drafted plan", Cost: 0.06},
	}
	switch branchRef {
	case "a1111111":
		turns = append(turns,
			query.TurnRow{Seq: 3, Kind: "human", At: now.Add(-3 * time.Hour), Prompt: "Fix Clash Verge fake-ip", Headline: "Fix Clash Verge fake-ip", Cost: 0.04},
		)
	default:
		turns = append(turns,
			query.TurnRow{Seq: 3, Kind: "human", At: now.Add(-2 * time.Hour), Prompt: "Audit FortiGate-60E", Headline: "Audit FortiGate-60E", Cost: 0.08},
			query.TurnRow{Seq: 4, Kind: "human", At: now.Add(-time.Hour), Prompt: "Commit changes", Headline: "Commit changes", Cost: 0.02},
		)
	}
	return &query.TurnList{
		Session:  s.det.SessionRow,
		BranchID: branchRef,
		Turns:    turns,
	}, nil
}

func (s *branchSrc) BranchTurnRange(_ context.Context, _ string, branchRef string, from, to int, _ bool) ([]*query.TurnDetail, error) {
	tl, _ := s.BranchTurns(context.Background(), "", branchRef)
	var out []*query.TurnDetail
	for _, tr := range tl.Turns {
		if tr.Seq >= from && tr.Seq <= to {
			turn := &conv.Turn{
				Seq:     tr.Seq,
				Speaker: "Pi",
				Entries: []conv.Entry{
					{Kind: conv.KindPrompt, At: tr.At, Text: tr.Prompt},
					{Kind: conv.KindText, At: tr.At, Text: "Reply for " + tr.Prompt},
				},
			}
			out = append(out, &query.TurnDetail{Session: s.det.SessionRow, Row: tr, Turn: turn, BranchID: branchRef, Prev: -1, Next: -1})
		}
	}
	return out, nil
}

func sampleBranchDetail() *query.SessionDetail {
	now := time.Date(2026, 12, 2, 6, 0, 0, 0, time.UTC)
	row := query.SessionRow{
		Account: "pi",
		Tool:    account.Pi,
		ID:      "01a1c501-1c8c-74d3-9cfd-3b3124b997b4",
		Title:   "Lattice cluster migration",
		Cwd:     "/work/setup-vpn",
		Project: "setup-vpn",
		Started: now.Add(-48 * time.Hour),
		Last:    now,
		Prompts: 4,
		Leaves:  2,
	}
	return &query.SessionDetail{
		SessionRow: row,
		Branches: []query.BranchRow{
			{
				EndID: "f1111111", StartID: "r0000000", IsLeaf: false, IsActive: true, Children: 2, Depth: 0,
				Prompts: 2, Replies: 20, ToolCalls: 30, Compactions: 1,
				First: now.Add(-48 * time.Hour), Last: now.Add(-24 * time.Hour),
				FirstPrompt: "Start migration", LastPrompt: "Drafted plan",
			},
			{
				EndID: "a1111111", StartID: "a0000000", ParentEndID: "f1111111", IsLeaf: true, IsActive: false, LeafIndex: 1, Depth: 1,
				Label: "clash-fix", Prompts: 1, Replies: 12, ToolCalls: 15,
				First: now.Add(-12 * time.Hour), Last: now.Add(-6 * time.Hour),
				FirstPrompt: "Fix Clash Verge fake-ip", LastPrompt: "Fix Clash Verge fake-ip",
			},
			{
				EndID: "b2222222", StartID: "b0000000", ParentEndID: "f1111111", IsLeaf: true, IsActive: true, LeafIndex: 2, Depth: 1,
				Label: "fortigate", Prompts: 2, Replies: 10, ToolCalls: 8, Compactions: 1,
				First: now.Add(-2 * time.Hour), Last: now,
				FirstPrompt: "Audit FortiGate-60E", LastPrompt: "Commit changes",
			},
		},
	}
}

func runPreviewCmd(v *viewer, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	if msg != nil {
		_, next := v.Update(msg)
		if next != nil {
			if m2 := next(); m2 != nil {
				v.Update(m2)
			}
		}
	}
}

func TestBranchesScreenInlineExpandAndNavigation(t *testing.T) {
	src := &branchSrc{det: sampleBranchDetail()}
	v := &viewer{ctx: context.Background(), src: src, loc: time.UTC, rendered: map[string]string{}}
	sess, err := v.sessionsScreen()
	if err != nil {
		t.Fatal(err)
	}
	v.stack = []*screen{sess}
	v.w, v.h = 140, 34
	v.resize()

	// Session list footer offers b/B branches on multi-branch Pi session.
	if !strings.Contains(ansi.Strip(v.footer()), "b/B branches") {
		t.Fatalf("expected b/B branches in footer, got: %q", ansi.Strip(v.footer()))
	}

	// Opening `ccli view <id>` directly on a multi-branch Pi session starts on
	// the branch tree; passing --branch skips straight to that branch's turns.
	direct, err := v.initialSessionScreen("pi:01a1c501", "")
	if err != nil || direct.role != branchesRole {
		t.Fatalf("initialSessionScreen without --branch: role=%v err=%v, want branchesRole", direct.role, err)
	}
	directBranch, err := v.initialSessionScreen("pi:01a1c501", "#1")
	if err != nil || directBranch.role != turnsRole {
		t.Fatalf("initialSessionScreen with --branch: role=%v err=%v, want turnsRole", directBranch.role, err)
	}

	// Pressing lowercase b pushes branchesRole, positioned on active leaf b2222222,
	// with its compact turns auto-expanded inline right underneath it.
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "b"}))
	if v.cur().role != branchesRole {
		t.Fatalf("role = %v, want branchesRole", v.cur().role)
	}
	if idx := v.cur().list.selected(); idx < 0 || v.cur().list.all[idx].id != "b2222222" {
		t.Fatalf("selected = %d, want b2222222", idx)
	}
	if !v.cur().branchExpanded["b2222222"] {
		t.Fatal("expected compact active leaf b2222222 to auto-expand inline")
	}

	// Filtering by a turn's prompt keeps both the parent segment and the turn visible.
	v.cur().list.filter = "commit"
	v.cur().list.apply()
	if len(v.cur().list.shown) != 2 || v.cur().list.all[v.cur().list.shown[0]].id != "b2222222" || v.cur().list.all[v.cur().list.shown[1]].id != "b2222222:4" {
		t.Fatalf("filtered expanded tree = %v, want [b2222222, b2222222:4]", v.cur().list.shown)
	}
	v.cur().list.filter = ""
	v.cur().list.apply()
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "0"})) // re-select b2222222 after clearing filter

	// Moving down enters the first inline turn of b2222222 and renders the FULL turn preview!
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "j"}))
	curRow := v.cur().list.all[v.cur().list.selected()]
	if !curRow.isTurn || curRow.id != "b2222222:3" {
		t.Fatalf("after j from expanded segment: got id=%q isTurn=%v, want b2222222:3", curRow.id, curRow.isTurn)
	}
	turnView := ansi.Strip(v.View().Content)
	if !strings.Contains(turnView, "Reply for Audit FortiGate-60E") {
		t.Fatalf("expected inline turn full transcript in preview:\n%s", turnView)
	}

	// "b" from an expanded turn row solos that complete branch (turns 1..4)
	// with ancestor segment headers AND lands right on that exact turn (Turn 3).
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "b"}))
	if v.cur().role != turnsRole || len(v.stack) != 3 {
		t.Fatalf("after b on expanded turn: role=%v depth=%d", v.cur().role, len(v.stack))
	}
	if sel := v.cur().list.all[v.cur().list.selected()]; sel.turnSeq != 3 {
		t.Fatalf("solo branch selected turn %d, want 3", sel.turnSeq)
	}
	soloView := ansi.Strip(v.View().Content)
	for _, want := range []string{"f1111111", "b2222222", "2 branches", "Reply for Audit FortiGate-60E"} {
		if !strings.Contains(soloView, want) {
			t.Fatalf("expected %q in solo branch view:\n%s", want, soloView)
		}
	}

	// "s" sorts solo branch by cost (dropping segment headers) while keeping Turn 3 selected.
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "s"}))
	for _, it := range v.cur().list.all {
		if it.header {
			t.Fatalf("unexpected header in cost-sorted solo branch: %q", it.id)
		}
	}
	if sel := v.cur().list.all[v.cur().list.selected()]; sel.turnSeq != 3 {
		t.Fatalf("after cost sort: selected turn %d, want 3", sel.turnSeq)
	}
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "s"})) // restore chronological order

	// "b" from solo branch pops cleanly back to the tree (branchesRole).
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "b"}))
	if v.cur().role != branchesRole || len(v.stack) != 2 {
		t.Fatalf("after b from solo branch: role=%v depth=%d, want branchesRole depth 2", v.cur().role, len(v.stack))
	}

	// Pressing left from an inline turn jumps back to its parent segment b2222222;
	// pressing left again collapses b2222222.
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Code: tea.KeyLeft}))
	if got := v.cur().list.all[v.cur().list.selected()].id; got != "b2222222" {
		t.Fatalf("after left from turn: selected %q, want b2222222", got)
	}
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Code: tea.KeyLeft}))
	if v.cur().branchExpanded["b2222222"] {
		t.Fatal("expected second left to collapse b2222222")
	}

	// Pressing Enter on collapsed segment expands it inline (does NOT push a new screen).
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Code: tea.KeyEnter}))
	if len(v.stack) != 2 || !v.cur().branchExpanded["b2222222"] {
		t.Fatalf("Enter on segment should expand inline: depth=%d expanded=%v", len(v.stack), v.cur().branchExpanded["b2222222"])
	}

	// "p" jumps to parent fork point f1111111 and shows diverging branches in preview.
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "p"}))
	if got := v.cur().list.all[v.cur().list.selected()].id; got != "f1111111" {
		t.Fatalf("after p: selected %q, want f1111111", got)
	}
	forkView := ansi.Strip(v.View().Content)
	if !strings.Contains(forkView, "Branches from here") {
		t.Fatalf("expected Branches from here in fork preview:\n%s", forkView)
	}

	// "e" expands all segments in the tree (3 segments + 5 turns = 8 rows); "E" collapses all (3 rows).
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "e"}))
	if got := len(v.cur().list.all); got != 8 {
		t.Fatalf("after e (expand all): rows=%d, want 8", got)
	}
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "E"}))
	if got := len(v.cur().list.all); got != 3 {
		t.Fatalf("after E (collapse all): rows=%d, want 3", got)
	}

	// "F" -> Forks-only (1 row); "L" -> Leaves-only (2 rows); "v" -> Graph (3 rows).
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "F"}))
	if len(v.cur().list.all) != 1 || v.cur().branchMode != branchViewForks {
		t.Fatalf("forks mode: count=%d mode=%v", len(v.cur().list.all), v.cur().branchMode)
	}
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "L"}))
	if len(v.cur().list.all) != 2 || v.cur().branchMode != branchViewLeaves {
		t.Fatalf("leaves mode: count=%d mode=%v", len(v.cur().list.all), v.cur().branchMode)
	}
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "v"}))
	if len(v.cur().list.all) != 3 || v.cur().branchMode != branchViewGraph {
		t.Fatalf("graph mode after v: count=%d mode=%v", len(v.cur().list.all), v.cur().branchMode)
	}

	// "b" on a segment opens its solo branch turns screen (starting at latest turn); "b" pops back to branchesRole.
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "0"}))
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "b"}))
	if v.cur().role != turnsRole || len(v.stack) != 3 {
		t.Fatalf("after b on segment: role=%v depth=%d", v.cur().role, len(v.stack))
	}
	if sel := v.cur().list.all[v.cur().list.selected()]; sel.turnSeq != 4 {
		t.Fatalf("solo branch from segment selected turn %d, want latest turn 4", sel.turnSeq)
	}
	runPreviewCmd(v, v.key(tea.KeyPressMsg{Text: "b"}))
	if v.cur().role != branchesRole || len(v.stack) != 2 {
		t.Fatalf("pressing b from branch turns should pop back, got role=%v depth=%d", v.cur().role, len(v.stack))
	}

	// Starting directly in `--branch` turnsRole and toggling b -> tree -> b keeps stack depth at 2.
	v2 := &viewer{ctx: context.Background(), src: src, loc: time.UTC, rendered: map[string]string{}, w: 140, h: 34}
	startBranch, err := v2.turnsScreenBranch("pi:01a1c501", "a1111111")
	if err != nil {
		t.Fatal(err)
	}
	v2.stack = []*screen{startBranch}
	v2.resize()
	runPreviewCmd(v2, v2.key(tea.KeyPressMsg{Text: "b"}))
	if v2.cur().role != branchesRole {
		t.Fatalf("b from --branch turnsRole: role=%v, want branchesRole", v2.cur().role)
	}
	if got := v2.cur().list.all[v2.cur().list.selected()].id; got != "a1111111" {
		t.Fatalf("b from --branch a1111111 should focus a1111111 in tree, got %q", got)
	}
	runPreviewCmd(v2, v2.key(tea.KeyPressMsg{Text: "0"}))
	runPreviewCmd(v2, v2.key(tea.KeyPressMsg{Text: "b"}))
	if v2.cur().role != turnsRole || len(v2.stack) != 2 {
		t.Fatalf("solo another branch from tree should keep stack depth 2, got role=%v depth=%d", v2.cur().role, len(v2.stack))
	}
}
