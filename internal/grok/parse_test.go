package grok

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lr00rl/ccli/internal/conv"
)

func TestParseAgentHostAndDaemonLinks(t *testing.T) {
	home := t.TempDir()
	parentID := "11111111-1111-1111-1111-111111111111"
	childID := "22222222-2222-2222-2222-222222222222"
	toolCallID := "0_tool_spawn_1"

	// Create data.sqlite with subagentInvocation link
	ahDir := filepath.Join(home, "agent-host")
	if err := os.MkdirAll(filepath.Join(ahDir, "sessions", parentID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ahDir, "sessions", childID), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDataSQLite(t, filepath.Join(ahDir, "data.sqlite"), parentID, parentID, toolCallID, childID)

	links := ReadDaemonLinks(home)
	link, ok := links[childID]
	if !ok {
		t.Fatalf("expected daemon link for %s", childID)
	}
	if link.ParentSession != parentID || link.ToolCallID != toolCallID {
		t.Fatalf("got link %+v", link)
	}

	// Build parent session.sqlite
	parentDir := filepath.Join(ahDir, "sessions", parentID)
	blobs := [][]byte{
		[]byte(`{"role":"system","content":"You are Grok."}`),
		[]byte(`{"role":"user","content":"<user_info>\nWorkspace Path: /work/demo\n</user_info>"}`),
		[]byte(`{"role":"user","content":[{"type":"text","text":"<timestamp>Thursday, Dec 10, 2026, 8:24 AM (UTC-8)</timestamp>\n<user_query>\nInspect the repo\n</user_query>"}]}`),
		[]byte(`{"role":"assistant","id":"1","content":[{"type":"reasoning","text":"Checking files","providerOptions":{"cursor":{"modelName":"gemini-4-carbon-high"}}},{"type":"tool-call","toolCallId":"0_tool_1","toolName":"Read","args":{"path":"README.md"}},{"type":"tool-call","toolCallId":"` + toolCallID + `","toolName":"CallDynamicTool","args":{"arguments":{"prompt":"review","description":"Code review"}}}]}`),
		[]byte(`{"role":"tool","id":"0_tool_1","content":[{"type":"tool-result","toolCallId":"0_tool_1","toolName":"Read","result":"hello world"}]}`),
		[]byte(`{"role":"assistant","id":"2","content":[{"type":"text","text":"Done inspecting."}]}`),
	}
	rootHex := writeSessionSQLite(t, filepath.Join(parentDir, "session.sqlite"), parentID, "Demo Grok Session", "gemini-4-carbon", blobs)
	mustWrite(t, filepath.Join(parentDir, "meta.json"), `{"sessionId":"`+parentID+`","createdAtMs":1796919872000,"updatedAtMs":1796920000000,"title":"Demo Grok Session","workspacePaths":["/work/demo"],"latestRootBlobIdHex":"`+rootHex+`"}`)
	mustWrite(t, filepath.Join(parentDir, "grok-session-model"), "gemini-4-carbon\n")
	mustWrite(t, filepath.Join(parentDir, "usage.json"), `{
	  "sessionId": "`+parentID+`",
	  "session": {"primaryModelId":"gemini-4-carbon"},
	  "turns": [{
	    "turnNumber": 1,
	    "endedAt": "2026-12-10T16:30:00Z",
	    "turnId": "t1",
	    "modelUsage": {
	      "gemini-4-carbon": {"inputTokens": 1000, "outputTokens": 200, "cachedReadTokens": 700, "cacheCreationTokens": 100}
	    }
	  }]
	}`)

	res, _, err := Parse(filepath.Join(parentDir, "session.sqlite"), parentID, "", false)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.Cwd != "/work/demo" || res.AITitle != "Demo Grok Session" {
		t.Fatalf("meta mismatch: cwd=%q title=%q", res.Cwd, res.AITitle)
	}
	if res.TypedPrompts != 1 || res.FirstPrompt != "Inspect the repo" {
		t.Fatalf("prompt mismatch: typed=%d first=%q", res.TypedPrompts, res.FirstPrompt)
	}
	if res.ToolCalls != 2 || res.Tools["Read"] != 1 {
		t.Fatalf("tools mismatch: calls=%d map=%v", res.ToolCalls, res.Tools)
	}
	if len(res.Responses) != 1 {
		t.Fatalf("expected 1 response, got %d", len(res.Responses))
	}
	u := res.Responses[0].Usage
	if u.Input != 200 || u.Output != 200 || u.CacheRead != 700 || u.Cache5m != 100 {
		t.Fatalf("usage mismatch: %+v", u)
	}

	turns, err := ReadRange(filepath.Join(parentDir, "session.sqlite"))
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if len(turns) != 1 {
		t.Fatalf("expected 1 turn, got %d", len(turns))
	}
	var gotThink, gotTool, gotText bool
	for _, e := range turns[0].Entries {
		switch e.Kind {
		case conv.KindThinking:
			gotThink = true
		case conv.KindTool:
			if e.Call != nil && e.Call.Name == "Read" && e.Call.Done && e.Call.Output == "hello world" {
				gotTool = true
			}
		case conv.KindText:
			if e.Text == "Done inspecting." {
				gotText = true
			}
		}
	}
	if !gotThink || !gotTool || !gotText {
		t.Fatalf("missing turn entries: think=%v tool=%v text=%v", gotThink, gotTool, gotText)
	}
}

func TestParseLegacyUpdates(t *testing.T) {
	dir := t.TempDir()
	sessDir := filepath.Join(dir, "sessions", "%2Fwork%2Flegacy", "aaaa-bbbb")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sessDir, "summary.json"), `{
	  "info": {"id":"aaaa-bbbb","cwd":"/work/legacy"},
	  "created_at": "2026-12-08T10:00:00Z",
	  "generated_title": "Legacy Grok Chat",
	  "current_model_id": "grok-4"
	}`)
	updates := filepath.Join(sessDir, "updates.jsonl")
	mustWrite(t, updates, ""+
		`{"timestamp":1796724001,"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Hello "}}}}`+"\n"+
		`{"timestamp":1796724002,"params":{"update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Grok"}}}}`+"\n"+
		`{"timestamp":1796724003,"params":{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Thinking..."}}}}`+"\n"+
		`{"timestamp":1796724004,"params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c1","rawInput":{"path":"a.go"},"_meta":{"x.ai/tool":{"name":"read_file"}}}}}`+"\n"+
		`{"timestamp":1796724005,"params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","status":"completed","rawOutput":{"output":"package main"}}}}`+"\n"+
		`{"timestamp":1796724006,"params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hi there!"}}}}`+"\n"+
		`{"timestamp":1796724007,"params":{"update":{"sessionUpdate":"turn_completed","usage":{"modelUsage":{"grok-4":{"inputTokens":500,"outputTokens":50,"cachedReadTokens":300,"cacheCreationTokens":0}}}}}}`+"\n")

	res, _, err := Parse(updates, "aaaa-bbbb", "", false)
	if err != nil {
		t.Fatalf("Parse updates: %v", err)
	}
	if res.Cwd != "/work/legacy" || res.AITitle != "Legacy Grok Chat" {
		t.Fatalf("meta mismatch: %q %q", res.Cwd, res.AITitle)
	}
	if res.TypedPrompts != 1 || res.FirstPrompt != "Hello Grok" {
		t.Fatalf("prompt mismatch: %d %q", res.TypedPrompts, res.FirstPrompt)
	}
	if res.ToolCalls != 1 || len(res.Responses) != 1 || res.Responses[0].Usage.Input != 200 {
		t.Fatalf("usage/tools mismatch: tools=%d resps=%+v", res.ToolCalls, res.Responses)
	}
	turns, err := ReadRange(updates)
	if err != nil || len(turns) != 1 {
		t.Fatalf("ReadRange updates: err=%v turns=%d", err, len(turns))
	}
}

func writeSessionSQLite(t *testing.T, dbPath, sid, title, model string, blobs [][]byte) string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);
		CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`)
	if err != nil {
		t.Fatal(err)
	}
	var root []byte
	for _, b := range blobs {
		sum := sha256.Sum256(b)
		h := hex.EncodeToString(sum[:])
		if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "agentKv:blob:"+h, b); err != nil {
			t.Fatal(err)
		}
		// Protobuf field 1, wire type 2, length 32
		root = append(root, 0x0a, 32)
		root = append(root, sum[:]...)
	}
	rsum := sha256.Sum256(root)
	rhex := hex.EncodeToString(rsum[:])
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, "agentKv:blob:"+rhex, root); err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`INSERT INTO ItemTable(key, value) VALUES('agentHost:sessionManifest', ?)`,
		`{"sessionId":"`+sid+`","latestRootBlobIdHex":"`+rhex+`"}`)
	_, _ = db.Exec(`INSERT INTO ItemTable(key, value) VALUES('agentHost:listingProjection', ?)`,
		`{"title":"`+title+`","updatedAtMs":1796920000000}`)
	_, _ = db.Exec(`INSERT INTO ItemTable(key, value) VALUES('agentHost:turnModel', ?)`,
		`{"modelId":"`+model+`"}`)
	return rhex
}

func writeDataSQLite(t *testing.T, dbPath, root, parent, toolCall, child string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`)
	if err != nil {
		t.Fatal(err)
	}
	var pb []byte
	addStr := func(field byte, s string) {
		pb = append(pb, (field<<3)|2, byte(len(s)))
		pb = append(pb, s...)
	}
	addStr(1, root)
	addStr(2, parent)
	addStr(3, toolCall)
	addStr(4, child)
	key := "agentHostDaemon:subagentInvocation:" + root + ":" + parent + ":" + toolCall
	if _, err := db.Exec(`INSERT INTO cursorDiskKV(key, value) VALUES(?, ?)`, key, pb); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
