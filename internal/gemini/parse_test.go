package gemini

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lr00rl/ccli/internal/conv"
)

func TestParseSnapshotAndJSONL(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, "tmp", "my-proj")
	chatsDir := filepath.Join(projDir, "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, ".project_root"), []byte("/work/my-proj\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := filepath.Join(chatsDir, "session-2026-04-03T19-23-615739eb.json")
	if err := os.WriteFile(snap, []byte(`{
	  "sessionId": "615739eb-7b74-4462-aa21-c5708042346a",
	  "startTime": "2026-04-03T19:26:46.248Z",
	  "lastUpdated": "2026-04-03T19:27:16.528Z",
	  "messages": [
	    {"id":"u1","timestamp":"2026-04-03T19:26:46.248Z","type":"user","content":[{"text":"Fix dark theme"}]},
	    {"id":"g1","timestamp":"2026-04-03T19:26:57.926Z","type":"gemini","model":"gemini-3-flash-preview","content":"Done!","thoughts":[{"subject":"Plan","description":"Adjust palette"}],"tokens":{"input":1000,"output":200,"cached":600,"thoughts":50,"total":1250},"toolCalls":[{"id":"tc1","name":"read_file","status":"success","args":{"file_path":"dark.css"},"result":[{"functionResponse":{"response":{"output":"body{}"}}}]}]}
	  ]
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	bySlug, byHash := ProjectDirs(home)
	cwd := ResolveCwd(home, projDir, bySlug, byHash)
	if cwd != "/work/my-proj" {
		t.Fatalf("cwd = %q", cwd)
	}
	h, ok := ReadHeader(snap)
	if !ok || h.SessionID != "615739eb-7b74-4462-aa21-c5708042346a" {
		t.Fatalf("ReadHeader = %+v %v", h, ok)
	}
	res, err := Parse(snap, cwd)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.TypedPrompts != 1 || res.FirstPrompt != "Fix dark theme" || res.ToolCalls != 1 {
		t.Fatalf("counts mismatch: %+v", res)
	}
	if len(res.Responses) != 1 {
		t.Fatalf("responses = %d", len(res.Responses))
	}
	u := res.Responses[0].Usage
	if u.Input != 400 || u.Output != 250 || u.CacheRead != 600 {
		t.Fatalf("usage = %+v, want input=400 output=250 cacheRead=600", u)
	}
	turns, err := ReadRange(snap)
	if err != nil || len(turns) != 1 {
		t.Fatalf("ReadRange: err=%v turns=%d", err, len(turns))
	}
	var hasThink, hasTool, hasText bool
	for _, e := range turns[0].Entries {
		switch e.Kind {
		case conv.KindThinking:
			hasThink = true
		case conv.KindTool:
			hasTool = e.Call != nil && e.Call.Output == "body{}"
		case conv.KindText:
			hasText = e.Text == "Done!"
		}
	}
	if !hasThink || !hasTool || !hasText {
		t.Fatalf("missing entries: think=%v tool=%v text=%v", hasThink, hasTool, hasText)
	}

	// JSONL with $rewindTo
	jl := filepath.Join(chatsDir, "session-2026-04-04T10-00-abcd1234.jsonl")
	if err := os.WriteFile(jl, []byte(""+
		`{"sessionId":"abcd1234-0000-0000-0000-000000000000","startTime":"2026-04-04T10:00:00Z"}`+"\n"+
		`{"id":"m1","timestamp":"2026-04-04T10:00:01Z","type":"user","content":"First prompt"}`+"\n"+
		`{"id":"m2","timestamp":"2026-04-04T10:00:05Z","type":"gemini","model":"gemini-2.5-flash","content":"First reply","tokens":{"input":500,"output":100,"cached":200}}`+"\n"+
		`{"id":"m3","timestamp":"2026-04-04T10:00:10Z","type":"user","content":"Rewound prompt"}`+"\n"+
		`{"$rewindTo":"m2"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := Parse(jl, cwd)
	if err != nil {
		t.Fatalf("Parse jsonl: %v", err)
	}
	if res2.TypedPrompts != 1 || len(res2.Responses) != 1 {
		t.Fatalf("jsonl rewind failed: prompts=%d resps=%d", res2.TypedPrompts, len(res2.Responses))
	}
}
