package index_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/index"
	"github.com/lr00rl/ccli/internal/pricing"
	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/store"
)

func TestIndexExtendedPlatforms(t *testing.T) {
	root := t.TempDir()
	clineDir := filepath.Join(root, ".cline", "data", "sessions")
	qoderDir := filepath.Join(root, ".qoder")
	wbDir := filepath.Join(root, ".workbuddy")
	cbDir := filepath.Join(root, ".codebuddy")
	agyDir := filepath.Join(root, ".gemini", "antigravity-cli")
	devinDir := filepath.Join(root, "devin", "cli")
	hermesDir := filepath.Join(root, ".hermes")
	dshDir := filepath.Join(root, ".dsh")
	zcodeDir := filepath.Join(root, ".zcode")
	stepDir := filepath.Join(root, ".stepcode", "agent")

	seedCline(t, clineDir)
	seedQoder(t, qoderDir)
	seedWorkBuddy(t, wbDir, "wb111111-1111-1111-1111-111111111111", "/work/wbapp")
	seedWorkBuddy(t, cbDir, "cb111111-1111-1111-1111-111111111111", "/work/cbapp")
	seedAgy(t, agyDir)
	seedDevin(t, devinDir)
	seedHermes(t, hermesDir)
	seedDsh(t, dshDir)
	seedZCode(t, zcodeDir)
	seedStepCode(t, stepDir)

	accts := []account.Account{
		{Name: "cline", Tool: account.Cline, Dir: clineDir},
		{Name: "qoder", Tool: account.Qoder, Dir: qoderDir},
		{Name: "workbuddy", Tool: account.WorkBuddy, Dir: wbDir},
		{Name: "codebuddy", Tool: account.CodeBuddy, Dir: cbDir},
		{Name: "agy", Tool: account.Agy, Dir: agyDir},
		{Name: "devin", Tool: account.Devin, Dir: devinDir},
		{Name: "hermes", Tool: account.Hermes, Dir: hermesDir},
		{Name: "dsh", Tool: account.Dsh, Dir: dshDir},
		{Name: "zcode", Tool: account.ZCode, Dir: zcodeDir},
		{Name: "stepcode", Tool: account.StepCode, Dir: stepDir},
	}

	st, err := store.Open(filepath.Join(root, "ccli.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	prices, err := pricing.Load("")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	stats, err := index.Run(ctx, st, accts, prices, index.Options{})
	if err != nil {
		t.Fatalf("index.Run: %v", err)
	}
	if stats.Errors != 0 {
		t.Fatalf("index errors = %d (%s)", stats.Errors, stats.FirstError)
	}

	q := query.New(st, accts)
	page, err := q.Sessions(ctx, query.Filter{})
	if err != nil {
		t.Fatalf("Sessions: %v", err)
	}
	byTool := map[account.Tool]query.SessionRow{}
	for _, s := range page.Sessions {
		byTool[s.Tool] = s
	}

	checks := []struct {
		tool      account.Tool
		cwd       string
		subagents int
		minInput  int64
	}{
		{account.Cline, "/work/clineapp", 1, 300},
		{account.Qoder, "/work/qoderapp", 0, 500},
		{account.WorkBuddy, "/work/wbapp", 0, 200},
		{account.CodeBuddy, "/work/cbapp", 0, 200},
		{account.Agy, "/work/agyapp", 1, 1500},
		{account.Devin, "/work/devinapp", 0, 700},
		{account.Hermes, "/work/hermesapp", 0, 900},
		{account.Dsh, "/work/dshapp", 1, 400},
		{account.ZCode, "/work/zcodeapp", 0, 350},
		{account.StepCode, "/work/stepapp", 1, 250},
	}

	for _, c := range checks {
		row, ok := byTool[c.tool]
		if !ok {
			t.Errorf("missing session for tool %s", c.tool)
			continue
		}
		if row.Cwd != c.cwd {
			t.Errorf("%s: cwd = %q, want %q", c.tool, row.Cwd, c.cwd)
		}
		if row.Subagents != c.subagents {
			t.Errorf("%s: subagents = %d, want %d", c.tool, row.Subagents, c.subagents)
		}
		if row.Prompts < 1 {
			t.Errorf("%s: prompts = %d, want >= 1", c.tool, row.Prompts)
		}
		if row.Tokens.Input < c.minInput {
			t.Errorf("%s: input tokens = %d, want >= %d", c.tool, row.Tokens.Input, c.minInput)
		}
		turns, err := q.TurnRange(ctx, row.Account+":"+row.ID, 1, 1, true)
		if err != nil || len(turns) != 1 || turns[0].Turn == nil {
			t.Errorf("%s: TurnRange failed: err=%v turns=%+v", c.tool, err, turns)
		}
	}

	// Second incremental run should re-parse 0 files.
	stats2, err := index.Run(ctx, st, accts, prices, index.Options{})
	if err != nil {
		t.Fatalf("second index.Run: %v", err)
	}
	if stats2.Parsed != 0 {
		t.Fatalf("expected 0 parsed on unchanged second run, got %d", stats2.Parsed)
	}
}

func seedCline(t *testing.T, root string) {
	t.Helper()
	sid := "cline111-1111-1111-1111-111111111111"
	dir := filepath.Join(root, sid)
	mustMkdir(t, dir)
	mustWriteFile(t, filepath.Join(dir, sid+".json"), `{"session_id":"`+sid+`","started_at":"2026-12-09T10:00:00Z","cwd":"/work/clineapp","metadata":{"title":"Cline Task"}}`)
	mustWriteFile(t, filepath.Join(dir, sid+".messages.json"), `{"messages":[
	  {"role":"user","ts":1796810400000,"content":[{"type":"text","text":"<user_input>Build API</user_input>"}]},
	  {"role":"assistant","ts":1796810405000,"modelInfo":{"id":"claude-sonnet-4-6"},"metrics":{"inputTokens":1000,"outputTokens":100,"cacheReadTokens":600,"cacheWriteTokens":100},"content":[{"type":"tool_use","id":"tu1","name":"read_file","input":{"path":"main.go"}},{"type":"text","text":"API built."}]}
	]}`)
	mustWriteFile(t, filepath.Join(dir, "sub-1.messages.json"), `{"messages":[
	  {"role":"user","ts":1796810402000,"content":"Explore code"},
	  {"role":"assistant","ts":1796810404000,"modelInfo":{"id":"claude-sonnet-4-6"},"metrics":{"inputTokens":200,"outputTokens":40,"cacheReadTokens":0,"cacheWriteTokens":0},"content":"Explored."}
	]}`)
}

func seedQoder(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(root, "projects", "-work-qoderapp")
	mustMkdir(t, dir)
	mustWriteFile(t, filepath.Join(dir, "qdr11111-1111-1111-1111-111111111111.jsonl"), ""+
		`{"type":"user","timestamp":"2026-12-09T10:00:00Z","cwd":"/work/qoderapp","sessionId":"qdr11111-1111-1111-1111-111111111111","message":{"role":"user","content":"Check tests"}}`+"\n"+
		`{"type":"assistant","timestamp":"2026-12-09T10:00:05Z","cwd":"/work/qoderapp","sessionId":"qdr11111-1111-1111-1111-111111111111","message":{"id":"msg_1","model":"claude-sonnet-4-6","usage":{"input_tokens":500,"output_tokens":80,"cache_read_input_tokens":200},"content":[{"type":"text","text":"All tests pass."}]}}`+"\n")
}

func seedWorkBuddy(t *testing.T, root, sid, cwd string) {
	t.Helper()
	dir := filepath.Join(root, "projects", "proj")
	mustMkdir(t, dir)
	mustWriteFile(t, filepath.Join(dir, sid+".jsonl"), ""+
		`{"type":"ai-title","aiTitle":"Buddy Chat","sessionId":"`+sid+`","cwd":"`+cwd+`","timestamp":1796810400000}`+"\n"+
		`{"type":"message","role":"user","sessionId":"`+sid+`","cwd":"`+cwd+`","timestamp":1796810401000,"content":[{"type":"input_text","text":"<system-reminder>sys</system-reminder><user_query>Fix CSS</user_query>"}]}`+"\n"+
		`{"type":"function_call","name":"Read","callId":"fc1","arguments":"{\"path\":\"a.css\"}","timestamp":1796810402000,"providerData":{"messageId":"m1","model":"gpt-5.4","usage":{"inputTokens":600,"outputTokens":90,"inputTokensDetails":[{"cached_tokens":400}]}}}`+"\n"+
		`{"type":"function_call_result","callId":"fc1","output":{"text":"body{}"},"timestamp":1796810403000}`+"\n"+
		`{"type":"message","role":"assistant","timestamp":1796810405000,"content":[{"type":"output_text","text":"CSS fixed."}],"providerData":{"messageId":"m1","model":"gpt-5.4","usage":{"inputTokens":600,"outputTokens":90,"inputTokensDetails":[{"cached_tokens":400}]}}}`+"\n")
}

func seedAgy(t *testing.T, root string) {
	t.Helper()
	pid := "agy11111-1111-1111-1111-111111111111"
	cid := "agysub11-1111-1111-1111-111111111111"
	for _, id := range []string{pid, cid} {
		mustMkdir(t, filepath.Join(root, "brain", id, ".system_generated", "logs"))
	}
	mustWriteFile(t, filepath.Join(root, "brain", pid, ".system_generated", "logs", "transcript_full.jsonl"), ""+
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-09T10:00:00Z","content":"<USER_REQUEST>\nInspect files\n</USER_REQUEST>"}`+"\n"+
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-09T10:00:05Z","input_tokens":1500,"cache_read_tokens":500,"output_tokens":80,"thinking":"Checking","tool_calls":[{"name":"read_file","args":{"Path":"a.txt"}}]}`+"\n"+
		`{"step_index":2,"source":"MODEL","type":"GENERIC","created_at":"2026-12-09T10:00:06Z","content":"1: hello"}`+"\n"+
		`{"step_index":3,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-09T10:00:08Z","content":"Done."}`+"\n")
	mustWriteFile(t, filepath.Join(root, "brain", cid, ".system_generated", "logs", "transcript_full.jsonl"), ""+
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-09T10:00:02Z","content":"Subtask"}`+"\n"+
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-09T10:00:04Z","input_tokens":300,"output_tokens":40,"content":"Sub done."}`+"\n")

	db, err := sql.Open("sqlite", filepath.Join(root, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, preview TEXT, workspace_uris TEXT, last_modified_time TEXT, parent_conversation_id TEXT, agent_name TEXT)`)
	_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES(?, 'Agy Chat', 'Inspect files', '["file:///work/agyapp"]', '2026-12-09T10:00:08Z', '', '')`, pid)
	_, _ = db.Exec(`INSERT INTO conversation_summaries VALUES(?, 'Sub', 'Subtask', '["file:///work/agyapp"]', '2026-12-09T10:00:04Z', ?, 'explorer')`, cid, pid)
	db.Close()
}

func seedDevin(t *testing.T, root string) {
	t.Helper()
	mustMkdir(t, root)
	db, err := sql.Open("sqlite", filepath.Join(root, "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`CREATE TABLE sessions (id TEXT PRIMARY KEY, working_directory TEXT, title TEXT, last_activity_at INTEGER);
		CREATE TABLE message_nodes (row_id INTEGER PRIMARY KEY, session_id TEXT, chat_message TEXT);`)
	_, _ = db.Exec(`INSERT INTO sessions VALUES('dev11111-1111-1111-1111-111111111111', '/work/devinapp', 'Devin Fix', 1796810410)`)
	_, _ = db.Exec(`INSERT INTO message_nodes VALUES(1, 'dev11111-1111-1111-1111-111111111111', '{"message_id":"m1","role":"user","content":"Fix CI","metadata":{"is_user_input":true,"created_at":"2026-12-09T10:00:00Z"}}')`)
	_, _ = db.Exec(`INSERT INTO message_nodes VALUES(2, 'dev11111-1111-1111-1111-111111111111', '{"message_id":"m2","role":"assistant","content":"CI fixed.","tool_calls":[{"name":"bash","arguments":{"command":"make test"}}],"metadata":{"request_id":"req1","generation_model":"swe-2-high","created_at":"2026-12-09T10:00:05Z","metrics":{"input_tokens":700,"output_tokens":120,"cache_read_tokens":300}}}')`)
	db.Close()
}

func seedHermes(t *testing.T, root string) {
	t.Helper()
	mustMkdir(t, root)
	db, err := sql.Open("sqlite", filepath.Join(root, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`
		CREATE TABLE sessions (id TEXT PRIMARY KEY, title TEXT, cwd TEXT, model TEXT, started_at REAL, ended_at REAL, last_activity_at REAL, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER);
		CREATE TABLE messages (id INTEGER PRIMARY KEY, session_id TEXT, role TEXT, content TEXT, reasoning TEXT, tool_calls TEXT, tool_call_id TEXT, tool_name TEXT, display_kind TEXT, timestamp REAL, active INTEGER);
		CREATE TABLE session_model_usage (session_id TEXT, model TEXT, task TEXT, input_tokens INTEGER, output_tokens INTEGER, cache_read_tokens INTEGER, cache_write_tokens INTEGER, last_seen REAL);
	`)
	_, _ = db.Exec(`INSERT INTO sessions VALUES('her11111-1111-1111-1111-111111111111','Hermes Run','/work/hermesapp','claude-sonnet-4-6',1796810400,1796810410,1796810410,900,150,400,0)`)
	_, _ = db.Exec(`INSERT INTO messages VALUES(1,'her11111-1111-1111-1111-111111111111','user','Run benchmarks','','','','','',1796810400,1)`)
	_, _ = db.Exec(`INSERT INTO messages VALUES(2,'her11111-1111-1111-1111-111111111111','assistant','Benchmarks complete.','Thinking...','[{"id":"tc1","function":{"name":"shell","arguments":"{\"command\":\"go test -bench=.\"}"}}]','','','',1796810405,1)`)
	_, _ = db.Exec(`INSERT INTO messages VALUES(3,'her11111-1111-1111-1111-111111111111','tool','ok','','','tc1','shell','',1796810406,1)`)
	_, _ = db.Exec(`INSERT INTO session_model_usage VALUES('her11111-1111-1111-1111-111111111111','claude-sonnet-4-6','',900,150,400,0,1796810410)`)
	db.Close()
}

func seedDsh(t *testing.T, root string) {
	t.Helper()
	pid := "dsh11111-1111-1111-1111-111111111111"
	cid := "dshsub11-1111-1111-1111-111111111111"
	pDir := filepath.Join(root, "sessions", "proj", pid)
	cDir := filepath.Join(root, "sessions", "proj", cid)
	mustMkdir(t, pDir)
	mustMkdir(t, cDir)
	mustWriteFile(t, filepath.Join(pDir, "session.v2.jsonl"), ""+
		`{"type":"session","version":2,"id":"`+pid+`","cwd":"/work/dshapp","createdAt":1796810400000}`+"\n"+
		`{"type":"session/title","time":1796810401000,"data":{"title":"DSH Session"}}`+"\n"+
		`{"type":"user/message","time":1796810402000,"data":{"source":{"kind":"user"},"content":"Analyze logs"}}`+"\n"+
		`{"type":"tool/call","time":1796810403000,"data":{"callId":"tc1","name":"grep","arguments":"{\"pattern\":\"ERR\"}"}}`+"\n"+
		`{"type":"assistant/message","time":1796810405000,"data":{"message":{"content":"No errors.","source":{"model":"deepseek-v4"}},"usage":{"inputTokens":400,"outputTokens":60,"cacheReadTokens":100,"cacheWriteTokens":0}}}`+"\n")
	mustWriteFile(t, filepath.Join(cDir, "session.v2.jsonl"), ""+
		`{"type":"session","version":2,"id":"`+cid+`","cwd":"/work/dshapp","createdAt":1796810403000,"parentSession":"`+pid+`","delegationDepth":1}`+"\n"+
		`{"type":"user/message","time":1796810403000,"data":{"source":{"kind":"user"},"content":"Scan subdir"}}`+"\n"+
		`{"type":"assistant/message","time":1796810404000,"data":{"message":{"content":"Clean.","source":{"model":"deepseek-v4"}},"usage":{"inputTokens":100,"outputTokens":20,"cacheReadTokens":0,"cacheWriteTokens":0}}}`+"\n")
}

func seedZCode(t *testing.T, root string) {
	t.Helper()
	dbDir := filepath.Join(root, "cli", "db")
	mustMkdir(t, dbDir)
	db, err := sql.Open("sqlite", filepath.Join(dbDir, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`
		CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
		CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, data TEXT);
		CREATE TABLE part (id TEXT PRIMARY KEY, session_id TEXT, message_id TEXT, data TEXT);
	`)
	_, _ = db.Exec(`INSERT INTO session VALUES('zcd11111-1111-1111-1111-111111111111','','/work/zcodeapp','ZCode Chat',1796810400000,1796810410000)`)
	_, _ = db.Exec(`INSERT INTO message VALUES('m0','zcd11111-1111-1111-1111-111111111111','{"role":"user","semantics":{"origin":"agent_runtime"},"time":{"created":1796810400000}}')`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p0','zcd11111-1111-1111-1111-111111111111','m0','{"type":"text","text":"Internal reminder"}')`)
	_, _ = db.Exec(`INSERT INTO message VALUES('m1','zcd11111-1111-1111-1111-111111111111','{"role":"user","semantics":{"origin":"real_user"},"time":{"created":1796810401000}}')`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p1','zcd11111-1111-1111-1111-111111111111','m1','{"type":"text","text":"Add dark mode"}')`)
	_, _ = db.Exec(`INSERT INTO message VALUES('m2','zcd11111-1111-1111-1111-111111111111','{"role":"assistant","model":{"id":"glm-5"},"tokens":{"input":350,"output":70,"cache":{"read":100,"write":0}},"time":{"created":1796810402000,"completed":1796810405000}}')`)
	_, _ = db.Exec(`INSERT INTO part VALUES('p2','zcd11111-1111-1111-1111-111111111111','m2','{"type":"text","text":"Dark mode added."}')`)
	db.Close()
}

func seedStepCode(t *testing.T, root string) {
	t.Helper()
	cwdDir := filepath.Join(root, "sessions", "--work-stepapp--")
	mustMkdir(t, cwdDir)
	leadID := "stp11111-1111-1111-1111-111111111111"
	mustWriteFile(t, filepath.Join(cwdDir, "2026-12-09T10-00-00_"+leadID+".jsonl"), ""+
		`{"type":"session","id":"`+leadID+`","cwd":"/work/stepapp","timestamp":"2026-12-09T10:00:00Z"}`+"\n"+
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-09T10:00:01Z","message":{"role":"user","content":"Optimize loop"}}`+"\n"+
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-09T10:00:05Z","message":{"role":"assistant","model":"step-3","content":[{"type":"text","text":"Optimized."}],"usage":{"input":250,"output":60}}}`+"\n")
	mustWriteFile(t, filepath.Join(cwdDir, "2026-12-09T10-00-02_subagent-child1.jsonl"), ""+
		`{"type":"session","id":"subagent-child1","cwd":"/work/stepapp","parentSessionId":"`+leadID+`","timestamp":"2026-12-09T10:00:02Z"}`+"\n"+
		`{"type":"message","id":"su1","parentId":null,"timestamp":"2026-12-09T10:00:02Z","message":{"role":"user","content":"Profile loop"}}`+"\n"+
		`{"type":"message","id":"sa1","parentId":"su1","timestamp":"2026-12-09T10:00:04Z","message":{"role":"assistant","model":"step-3","content":[{"type":"text","text":"Profiled."}],"usage":{"input":100,"output":30}}}`+"\n")
}
