package opencode

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lr00rl/ccli/internal/conv"
)

func TestOpenCodeDBv1Andv2(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
		CREATE TABLE session_message (session_id TEXT, seq INTEGER, type TEXT, data TEXT);
		CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, session_id TEXT, message_id TEXT, data TEXT);
	`)
	if err != nil {
		t.Fatal(err)
	}
	// v2 session
	_, err = db.Exec(`INSERT INTO session_v2 VALUES ('ses_v2', '', '/work/v2', 'OpenCode V2 Session', 1776000000000, 1776000010000)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO session_message VALUES ('ses_v2', 1, 'user', '{"text":"Add tests","time":{"created":1776000001000}}')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO session_message VALUES ('ses_v2', 2, 'assistant', '{"model":{"id":"claude-sonnet-4-6"},"cost":0.12,"tokens":{"input":500,"output":100,"reasoning":50,"cache":{"read":1000,"write":200}},"time":{"created":1776000002000,"completed":1776000005000},"content":[{"type":"reasoning","text":"Planning"},{"type":"tool","name":"bash","callID":"c1","state":{"status":"completed","input":{"command":"go test"},"output":"ok"}},{"type":"text","text":"Tests added."}]}')`)
	if err != nil {
		t.Fatal(err)
	}
	// v1 session (not yet migrated to v2)
	_, err = db.Exec(`INSERT INTO session VALUES ('ses_v1', '', '/work/v1', 'OpenCode V1 Session', 1775000000000, 1775000010000)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO message VALUES ('m1', 'ses_v1', '{"id":"m1","role":"user","time":{"created":1775000001000}}')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO part VALUES ('p1', 'ses_v1', 'm1', '{"type":"text","text":"Explain main.go"}')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO message VALUES ('m2', 'ses_v1', '{"id":"m2","role":"assistant","modelID":"gpt-5.4","tokens":{"input":400,"output":80,"cache":{"read":500,"write":0}},"time":{"created":1775000002000,"completed":1775000004000}}')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO part VALUES ('p2', 'ses_v1', 'm2', '{"type":"text","text":"It boots the CLI."}')`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	heads, err := List(dir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(heads) != 2 {
		t.Fatalf("expected 2 heads, got %d", len(heads))
	}
	for _, h := range heads {
		res, err := Parse(h.Path)
		if err != nil {
			t.Fatalf("Parse %s: %v", h.ID, err)
		}
		if res.TypedPrompts != 1 || len(res.Responses) != 1 {
			t.Fatalf("%s: prompts=%d resps=%d", h.ID, res.TypedPrompts, len(res.Responses))
		}
		if h.ID == "ses_v2" {
			if !res.Responses[0].HasCost || res.Responses[0].Cost != 0.12 || res.ToolCalls != 1 {
				t.Fatalf("v2 response/tools mismatch: %+v tools=%d", res.Responses[0], res.ToolCalls)
			}
			turns, err := ReadRange(h.Path)
			if err != nil || len(turns) != 1 {
				t.Fatalf("ReadRange v2: err=%v turns=%d", err, len(turns))
			}
			var gotTool bool
			for _, e := range turns[0].Entries {
				if e.Kind == conv.KindTool && e.Call != nil && e.Call.Output == "ok" {
					gotTool = true
				}
			}
			if !gotTool {
				t.Fatalf("v2 ReadRange missing tool call")
			}
		}
	}
}
