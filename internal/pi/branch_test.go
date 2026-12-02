package pi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lr00rl/ccli/internal/transcript"
)

const branchedSession = `{"type":"session","version":3,"id":"sess-br-1","timestamp":"2026-11-10T10:00:00Z","cwd":"/work/vpn"}
{"type":"message","id":"u1aaaaaa","parentId":null,"timestamp":"2026-11-10T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Start cluster migration"}]}}
{"type":"message","id":"a1aaaaaa","parentId":"u1aaaaaa","timestamp":"2026-11-10T10:00:10Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"Drafted plan"}],"usage":{"input":100,"output":20,"cost":{"total":0.05}}}}
{"type":"message","id":"u2bbbbbb","parentId":"a1aaaaaa","timestamp":"2026-11-11T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"继续"}]}}
{"type":"message","id":"a2bbbbbb","parentId":"u2bbbbbb","timestamp":"2026-11-11T10:00:10Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"Clash Verge fake-ip check complete"}],"usage":{"input":200,"output":40,"cost":{"total":0.08}}}}
{"type":"message","id":"u3cccccc","parentId":"a1aaaaaa","timestamp":"2026-11-12T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Optimize iOS clients"}]}}
{"type":"compaction","id":"c1cccccc","parentId":"u3cccccc","timestamp":"2026-11-12T10:00:05Z","summary":"Compacted earlier context"}
{"type":"message","id":"a3cccccc","parentId":"c1cccccc","timestamp":"2026-11-12T10:00:10Z","message":{"role":"assistant","provider":"deepseek","model":"deepseek-flash","content":[{"type":"text","text":"Updated Egern and Loon"}],"usage":{"input":300,"output":50,"cost":{"total":0.12}}}}
{"type":"label","id":"l1cccccc","parentId":"a3cccccc","timestamp":"2026-11-12T10:00:11Z","targetId":"a3cccccc","label":"ios-opt"}
{"type":"label","id":"l2cccccc","parentId":"l1cccccc","timestamp":"2026-11-12T10:00:12Z","targetId":"a2bbbbbb","label":"clash-fix"}
`

func TestParseBranchesAndLabels(t *testing.T) {
	res, err := Parse(strings.NewReader(branchedSession), "sess-br-1", transcript.State{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Leaves != 2 {
		t.Fatalf("Leaves = %d, want 2", res.Leaves)
	}
	if len(res.Branches) != 3 {
		t.Fatalf("len(Branches) = %d, want 3: %+v", len(res.Branches), res.Branches)
	}
	byEnd := map[string]transcript.Branch{}
	for _, b := range res.Branches {
		byEnd[b.EndID] = b
	}

	trunk := byEnd["a1aaaaaa"]
	if trunk.IsLeaf || !trunk.IsActive || trunk.Prompts != 1 || trunk.Replies != 1 {
		t.Fatalf("trunk = %+v", trunk)
	}
	b1 := byEnd["a2bbbbbb"]
	if !b1.IsLeaf || b1.IsActive || b1.ParentEndID != "a1aaaaaa" || b1.Label != "clash-fix" {
		t.Fatalf("b1 = %+v", b1)
	}
	// Low-signal "继续" pairs with the assistant's reply preview
	if !strings.Contains(b1.FirstPrompt, "Clash Verge fake-ip check complete") {
		t.Fatalf("b1.FirstPrompt = %q, want reply fallback", b1.FirstPrompt)
	}
	b2 := byEnd["l2cccccc"]
	if !b2.IsLeaf || !b2.IsActive || b2.ParentEndID != "a1aaaaaa" || b2.Label != "ios-opt" || b2.Compactions != 1 {
		t.Fatalf("b2 = %+v", b2)
	}
}

func TestReadBranchReadsOffActiveLeaf(t *testing.T) {
	p := filepath.Join(t.TempDir(), "2026-11-10T10-00-00Z_sess-br-1.jsonl")
	if err := os.WriteFile(p, []byte(branchedSession), 0o600); err != nil {
		t.Fatal(err)
	}

	// Active branch (l2cccccc): turns should be "Start cluster migration" and "Optimize iOS clients"
	resActive, turnsActive, err := ReadBranch(p, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(turnsActive) != 2 || len(resActive.Turns) != 2 {
		t.Fatalf("active turns = %d / %d, want 2", len(turnsActive), len(resActive.Turns))
	}
	if !strings.Contains(resActive.Turns[1].Text, "Optimize iOS clients") {
		t.Fatalf("active turn 2 = %q", resActive.Turns[1].Text)
	}

	// Alternate leaf a2bbbbbb: turns should be "Start cluster migration" and "继续"
	resAlt, turnsAlt, err := ReadBranch(p, "a2bbbbbb")
	if err != nil {
		t.Fatal(err)
	}
	if len(turnsAlt) != 2 || len(resAlt.Turns) != 2 {
		t.Fatalf("alt turns = %d / %d, want 2", len(turnsAlt), len(resAlt.Turns))
	}
	if resAlt.Turns[1].Text != "继续" {
		t.Fatalf("alt turn 2 = %q, want 继续", resAlt.Turns[1].Text)
	}

	// Fork point a1aaaaaa: only turn 1
	resFork, turnsFork, err := ReadBranch(p, "a1aaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	if len(turnsFork) != 1 || len(resFork.Turns) != 1 {
		t.Fatalf("fork turns = %d / %d, want 1", len(turnsFork), len(resFork.Turns))
	}

	// Unknown target id fails cleanly
	if _, _, err := ReadBranch(p, "deadbeef"); err == nil {
		t.Fatal("expected error for unknown target id")
	}
}

func TestLabelClearAndSubagentRunIDExtraction(t *testing.T) {
	const raw = `{"type":"session","version":3,"id":"s2","timestamp":"2026-11-10T10:00:00Z","cwd":"/w"}
{"type":"message","id":"u1","parentId":null,"timestamp":"2026-11-10T10:00:01Z","message":{"role":"user","content":"delegate work"}}
{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-11-10T10:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"subagent","arguments":{"agent":"worker"}}]}}
{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-11-10T10:00:03Z","message":{"role":"toolResult","toolCallId":"call_1","toolName":"subagent","content":[{"type":"text","text":"Async: worker [1902111a-4266-47f7-8814-ef1884d34d7e]"}]}}
{"type":"label","id":"l1","parentId":"r1","timestamp":"2026-11-10T10:00:04Z","targetId":"r1","label":"temp"}
{"type":"label","id":"l2","parentId":"l1","timestamp":"2026-11-10T10:00:05Z","targetId":"r1","label":""}
`
	res, err := Parse(strings.NewReader(raw), "s2", transcript.State{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Branches) != 1 || res.Branches[0].Label != "" {
		t.Fatalf("expected cleared label, got %+v", res.Branches)
	}
	const wantRun = "1902111a-4266-47f7-8814-ef1884d34d7e"
	if res.Targets[wantRun] != wantRun {
		t.Fatalf("Targets = %+v, want %s", res.Targets, wantRun)
	}
}
