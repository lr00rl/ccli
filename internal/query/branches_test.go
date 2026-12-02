package query_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/index"
	"github.com/lr00rl/ccli/internal/pricing"
	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/store"
)

func TestPiBranchesQueryAndRead(t *testing.T) {
	dir := t.TempDir()
	piDir := filepath.Join(dir, ".pi", "agent")
	sessDir := filepath.Join(piDir, "sessions", "--work-vpn--")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const sid = "11111111-2222-4333-8444-555555555555"
	const content = `{"type":"session","version":3,"id":"11111111-2222-4333-8444-555555555555","timestamp":"2026-11-10T10:00:00Z","cwd":"/work/vpn"}
{"type":"message","id":"u1111111","parentId":null,"timestamp":"2026-11-10T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Audit cluster"}]}}
{"type":"message","id":"a1111111","parentId":"u1111111","timestamp":"2026-11-10T10:00:05Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"Done audit"}],"usage":{"input":100,"output":20,"cost":{"total":0.04}}}}
{"type":"message","id":"u2222222","parentId":"a1111111","timestamp":"2026-11-11T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Fix Clash fake-ip"}]}}
{"type":"message","id":"a2222222","parentId":"u2222222","timestamp":"2026-11-11T10:00:05Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"Fake-ip fixed"}],"usage":{"input":150,"output":30,"cost":{"total":0.06}}}}
{"type":"message","id":"u3333333","parentId":"a1111111","timestamp":"2026-11-12T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Tune FortiGate"}]}}
{"type":"message","id":"a3333333","parentId":"u3333333","timestamp":"2026-11-12T10:00:05Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"FortiGate tuned"}],"usage":{"input":200,"output":40,"cost":{"total":0.09}}}}
{"type":"label","id":"l3333333","parentId":"a3333333","timestamp":"2026-11-12T10:00:06Z","targetId":"a3333333","label":"fortigate"}
{"type":"label","id":"l4444444","parentId":"l3333333","timestamp":"2026-11-12T10:00:07Z","targetId":"a2222222","label":"clash"}
`
	if err := os.WriteFile(filepath.Join(sessDir, "2026-11-10T10-00-00Z_"+sid+".jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "ccli.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	accts := []account.Account{{Name: "pi", Tool: account.Pi, Dir: piDir}}
	ctx := context.Background()
	prices, _ := pricing.Load("")
	if _, err := index.Run(ctx, st, accts, prices, index.Options{}); err != nil {
		t.Fatal(err)
	}

	db := query.New(st, accts)
	page, err := db.Sessions(ctx, query.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Sessions) != 1 || page.Sessions[0].Leaves != 2 {
		t.Fatalf("sessions = %+v, want 1 session with 2 leaves", page.Sessions)
	}

	det, err := db.Session(ctx, "pi:"+sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(det.Branches) != 3 {
		t.Fatalf("branches = %+v, want 3", det.Branches)
	}

	// Resolve by label, #leaf, and prefix
	for _, tc := range []struct {
		ref, want string
	}{
		{"clash", "a2222222"},
		{"#1", "a2222222"},
		{"fortigate", "l4444444"},
		{"#2", "l4444444"},
		{"a111", "a1111111"},
	} {
		got, _, err := db.ResolveBranch(ctx, "pi:"+sid, tc.ref)
		if err != nil || got != tc.want {
			t.Fatalf("ResolveBranch(%q) = (%q, %v), want %q", tc.ref, got, err, tc.want)
		}
	}

	// Read off-active branch turns & turn range
	tl, err := db.BranchTurns(ctx, "pi:"+sid, "clash")
	if err != nil {
		t.Fatal(err)
	}
	if tl.BranchID != "a2222222" || tl.BranchLabel != "clash" || len(tl.Turns) != 2 {
		t.Fatalf("BranchTurns = %+v", tl)
	}
	if !strings.Contains(tl.Turns[1].Prompt, "Fix Clash fake-ip") {
		t.Fatalf("turn 2 prompt = %q", tl.Turns[1].Prompt)
	}

	ds, err := db.BranchTurnRange(ctx, "pi:"+sid, "#1", 2, 2, false)
	if err != nil || len(ds) != 1 || ds[0].Turn == nil {
		t.Fatalf("BranchTurnRange = (%+v, %v)", ds, err)
	}
	if ds[0].BranchID != "a2222222" || ds[0].BranchLabel != "clash" {
		t.Fatalf("BranchTurnRange branch meta = %q / %q", ds[0].BranchID, ds[0].BranchLabel)
	}
	if len(ds[0].Turn.Entries) < 2 || !strings.Contains(ds[0].Turn.Entries[1].Text, "Fake-ip fixed") {
		t.Fatalf("turn entries = %+v", ds[0].Turn.Entries)
	}

	// Rewriting the session to a single linear branch clears old branch rows and leaves.
	const linear = `{"type":"session","version":3,"id":"11111111-2222-4333-8444-555555555555","timestamp":"2026-11-10T10:00:00Z","cwd":"/work/vpn"}
{"type":"message","id":"u1111111","parentId":null,"timestamp":"2026-11-10T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Audit cluster"}]}}
{"type":"message","id":"a1111111","parentId":"u1111111","timestamp":"2026-11-10T10:00:05Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"Done audit"}],"usage":{"input":100,"output":20,"cost":{"total":0.04}}}}
`
	if err := os.WriteFile(filepath.Join(sessDir, "2026-11-10T10-00-00Z_"+sid+".jsonl"), []byte(linear), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Run(ctx, st, accts, prices, index.Options{}); err != nil {
		t.Fatal(err)
	}
	det2, err := query.New(st, accts).Session(ctx, "pi:"+sid)
	if err != nil {
		t.Fatal(err)
	}
	if det2.Leaves != 1 || len(det2.Branches) != 1 {
		t.Fatalf("after linear rewrite: leaves=%d branches=%d, want 1/1", det2.Leaves, len(det2.Branches))
	}
}
