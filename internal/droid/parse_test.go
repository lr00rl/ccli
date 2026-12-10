package droid

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lr00rl/ccli/internal/conv"
)

func TestParseDroid(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sessions", "work-app")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jl := filepath.Join(sessDir, "d111-2222.jsonl")
	if err := os.WriteFile(jl, []byte(""+
		`{"type":"session_start","id":"d111-2222","title":"Refactor cache","cwd":"/work/app"}`+"\n"+
		`{"type":"message","id":"m1","timestamp":"2026-12-09T10:00:00Z","message":{"role":"user","content":"Clean up cache.go"}}`+"\n"+
		`{"type":"message","id":"m2","timestamp":"2026-12-09T10:00:05Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Inspecting cache.go"},{"type":"tool_use","id":"tu1","name":"Read","input":{"file_path":"cache.go"}}]}}`+"\n"+
		`{"type":"message","id":"m3","timestamp":"2026-12-09T10:00:06Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"package cache"}]}}`+"\n"+
		`{"type":"message","id":"m4","timestamp":"2026-12-09T10:00:10Z","message":{"role":"assistant","content":[{"type":"text","text":"Cache cleaned."}]}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SettingsPath(jl), []byte(`{"model":"claude-sonnet-4-6","tokenUsage":{"inputTokens":600,"outputTokens":120,"cacheReadTokens":1000,"cacheCreationTokens":100}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	h, ok := ReadHeader(jl)
	if !ok || h.ID != "d111-2222" || h.Cwd != "/work/app" {
		t.Fatalf("ReadHeader = %+v %v", h, ok)
	}
	res, err := Parse(jl)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.TypedPrompts != 1 || res.ToolCalls != 1 || len(res.Responses) != 1 || res.Responses[0].Usage.Input != 600 {
		t.Fatalf("Parse mismatch: prompts=%d tools=%d resps=%+v", res.TypedPrompts, res.ToolCalls, res.Responses)
	}
	turns, err := ReadRange(jl)
	if err != nil || len(turns) != 1 {
		t.Fatalf("ReadRange: err=%v turns=%d", err, len(turns))
	}
	var gotTool bool
	for _, e := range turns[0].Entries {
		if e.Kind == conv.KindTool && e.Call != nil && e.Call.Done && e.Call.Output == "package cache" {
			gotTool = true
		}
	}
	if !gotTool {
		t.Fatalf("missing paired tool_result")
	}
}
