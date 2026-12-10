package index_test

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/index"
	"github.com/lr00rl/ccli/internal/pricing"
	"github.com/lr00rl/ccli/internal/query"
	"github.com/lr00rl/ccli/internal/store"
)

func TestIndexMultiPlatformSessions(t *testing.T) {
	root := t.TempDir()
	grokHome := filepath.Join(root, ".grok")
	geminiHome := filepath.Join(root, ".gemini")
	kimiHome := filepath.Join(root, ".kimi")
	ocHome := filepath.Join(root, "opencode")
	ompHome := filepath.Join(root, ".omp", "agent")
	droidHome := filepath.Join(root, ".factory")

	// 1. Grok agent-host (parent + subagent with rollup usage split)
	seedGrok(t, grokHome)
	// 2. Gemini CLI
	seedGemini(t, geminiHome)
	// 3. Kimi Code
	seedKimi(t, kimiHome)
	// 4. OpenCode DB (v2)
	seedOpenCode(t, ocHome)
	// 5. oh-my-pi (with leading title line + subagent)
	seedOmp(t, ompHome)
	// 6. Factory Droid
	seedDroid(t, droidHome)

	accts := []account.Account{
		{Name: "grok", Tool: account.Grok, Dir: grokHome},
		{Name: "gemini", Tool: account.Gemini, Dir: geminiHome},
		{Name: "kimi", Tool: account.Kimi, Dir: kimiHome},
		{Name: "opencode", Tool: account.OpenCode, Dir: ocHome},
		{Name: "omp", Tool: account.Omp, Dir: ompHome},
		{Name: "droid", Tool: account.Droid, Dir: droidHome},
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

	// Verify Grok parent + subagent attribution
	gs, ok := byTool[account.Grok]
	if !ok {
		t.Fatalf("missing grok session")
	}
	if gs.Cwd != "/work/grokapp" || gs.Subagents != 1 || gs.Prompts != 1 || gs.Tokens.Input != 500 || gs.Tokens.Output != 150 {
		t.Fatalf("grok row = %+v", gs)
	}
	gdet, err := q.Session(ctx, "grok:"+gs.ID)
	if err != nil {
		t.Fatalf("grok Session: %v", err)
	}
	if gdet.Resume.Program != "grok" || !gdet.Resume.Available || gdet.Resume.ForkArg != "--fork-session" {
		t.Fatalf("grok resume = %+v", gdet.Resume)
	}
	gturns, err := q.TurnRange(ctx, "grok:"+gs.ID, 1, 1, true)
	if err != nil || len(gturns) != 1 || gturns[0].Turn == nil || len(gturns[0].Agents) != 1 {
		t.Fatalf("grok TurnRange: err=%v turns=%+v", err, gturns)
	}
	gagent, err := q.Agent(ctx, "grok:"+gs.ID, gturns[0].Agents[0].AgentID)
	if err != nil || len(gagent.Turns) != 1 || gagent.Agent.Tokens.Output != 50 {
		t.Fatalf("grok Agent: err=%v agent=%+v", err, gagent)
	}

	// Verify Gemini
	gm, ok := byTool[account.Gemini]
	if !ok || gm.Cwd != "/work/gemapp" || gm.Prompts != 1 || gm.Cost.USD <= 0 {
		t.Fatalf("gemini row = %+v (ok=%v)", gm, ok)
	}
	if tr, err := q.TurnRange(ctx, "gemini:"+gm.ID, 1, 1, true); err != nil || len(tr) != 1 || tr[0].Turn == nil {
		t.Fatalf("gemini TurnRange: err=%v", err)
	}

	// Verify Kimi
	km, ok := byTool[account.Kimi]
	if !ok || km.Cwd != "/work/kimiapp" || km.Prompts != 1 || km.Cost.USD <= 0 {
		t.Fatalf("kimi row = %+v (ok=%v)", km, ok)
	}
	if tr, err := q.TurnRange(ctx, "kimi:"+km.ID, 1, 1, true); err != nil || len(tr) != 1 || tr[0].Turn == nil {
		t.Fatalf("kimi TurnRange: err=%v", err)
	}

	// Verify OpenCode
	oc, ok := byTool[account.OpenCode]
	if !ok || oc.Cwd != "/work/ocapp" || oc.Prompts != 1 || oc.Cost.USD < 0.04 {
		t.Fatalf("opencode row = %+v (ok=%v)", oc, ok)
	}
	if tr, err := q.TurnRange(ctx, "opencode:"+oc.ID, 1, 1, true); err != nil || len(tr) != 1 || tr[0].Turn == nil {
		t.Fatalf("opencode TurnRange: err=%v", err)
	}

	// Verify omp (including subagent)
	om, ok := byTool[account.Omp]
	if !ok || om.Cwd != "/work/ompapp" || om.Prompts != 1 || om.Subagents != 1 || om.Title != "OMP Custom Title" {
		t.Fatalf("omp row = %+v (ok=%v)", om, ok)
	}
	if tr, err := q.TurnRange(ctx, "omp:"+om.ID, 1, 1, true); err != nil || len(tr) != 1 || tr[0].Turn == nil {
		t.Fatalf("omp TurnRange: err=%v", err)
	}

	// Verify Droid
	dr, ok := byTool[account.Droid]
	if !ok || dr.Cwd != "/work/droidapp" || dr.Prompts != 1 || dr.Tokens.Input != 800 {
		t.Fatalf("droid row = %+v (ok=%v)", dr, ok)
	}
	if tr, err := q.TurnRange(ctx, "droid:"+dr.ID, 1, 1, true); err != nil || len(tr) != 1 || tr[0].Turn == nil {
		t.Fatalf("droid TurnRange: err=%v", err)
	}

	// Second incremental run should re-parse 0 files (stable snapshot keys).
	stats2, err := index.Run(ctx, st, accts, prices, index.Options{})
	if err != nil {
		t.Fatalf("second index.Run: %v", err)
	}
	if stats2.Parsed != 0 {
		t.Fatalf("expected 0 parsed on unchanged second run, got %d", stats2.Parsed)
	}
}

func seedGrok(t *testing.T, home string) {
	t.Helper()
	parentID := "aaaa1111-1111-1111-1111-111111111111"
	childID := "bbbb2222-2222-2222-2222-222222222222"
	toolID := "0_tool_spawn_99"
	ahDir := filepath.Join(home, "agent-host")
	pDir := filepath.Join(ahDir, "sessions", parentID)
	cDir := filepath.Join(ahDir, "sessions", childID)
	mustMkdir(t, pDir)
	mustMkdir(t, cDir)

	// data.sqlite link
	ddb, err := sql.Open("sqlite", filepath.Join(ahDir, "data.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = ddb.Exec(`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`)
	var pb []byte
	for _, kv := range []struct {
		f byte
		s string
	}{{1, parentID}, {2, parentID}, {3, toolID}, {4, childID}} {
		pb = append(pb, (kv.f<<3)|2, byte(len(kv.s)))
		pb = append(pb, kv.s...)
	}
	_, _ = ddb.Exec(`INSERT INTO cursorDiskKV VALUES(?, ?)`, "agentHostDaemon:subagentInvocation:"+parentID+":"+parentID+":"+toolID, pb)
	ddb.Close()

	// Parent session.sqlite + meta.json + usage.json (with child rollup)
	pRoot := buildGrokSQLite(t, filepath.Join(pDir, "session.sqlite"), parentID, "Grok Demo", "gemini-4-carbon", [][]byte{
		[]byte(`{"role":"user","content":[{"type":"text","text":"<timestamp>Thursday, Dec 10, 2026, 8:00 AM (UTC-8)</timestamp>\n<user_query>\nBuild feature\n</user_query>"}]}`),
		[]byte(`{"role":"assistant","id":"1","content":[{"type":"tool-call","toolCallId":"` + toolID + `","toolName":"CallDynamicTool","args":{"arguments":{"prompt":"review","description":"Review diff"}}},{"type":"text","text":"All done."}]}`),
	})
	mustWriteFile(t, filepath.Join(pDir, "meta.json"), `{"sessionId":"`+parentID+`","createdAtMs":1796918400000,"updatedAtMs":1796918500000,"title":"Grok Demo","workspacePaths":["/work/grokapp"],"latestRootBlobIdHex":"`+pRoot+`"}`)
	mustWriteFile(t, filepath.Join(pDir, "usage.json"), `{
	  "sessionId":"`+parentID+`",
	  "turns":[
	    {"turnNumber":1,"endedAt":"2026-12-10T16:01:00Z","turnId":"parent-t1","modelUsage":{"gemini-4-carbon":{"inputTokens":1000,"outputTokens":100,"cachedReadTokens":600,"cacheCreationTokens":0}}},
	    {"turnNumber":1,"endedAt":"2026-12-10T16:00:50Z","turnId":"usage:`+childID+`:1","modelUsage":{"gemini-4-carbon":{"inputTokens":300,"outputTokens":50,"cachedReadTokens":200,"cacheCreationTokens":0}}}
	  ]
	}`)

	// Child session.sqlite + meta.json
	cRoot := buildGrokSQLite(t, filepath.Join(cDir, "session.sqlite"), childID, "", "claude-sonnet-4-6", [][]byte{
		[]byte(`{"role":"system","content":"You are operating as the \"code-reviewer\" custom subagent."}`),
		[]byte(`{"role":"user","content":[{"type":"text","text":"<timestamp>Thursday, Dec 10, 2026, 8:00 AM (UTC-8)</timestamp>\n<user_query>\nReview diff\n</user_query>"}]}`),
		[]byte(`{"role":"assistant","id":"1","content":[{"type":"text","text":"Looks clean."}]}`),
	})
	mustWriteFile(t, filepath.Join(cDir, "meta.json"), `{"sessionId":"`+childID+`","createdAtMs":1796918410000,"updatedAtMs":1796918450000,"workspacePaths":["/work/grokapp"],"latestRootBlobIdHex":"`+cRoot+`"}`)
}

func buildGrokSQLite(t *testing.T, dbPath, sid, title, model string, blobs [][]byte) string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, _ = db.Exec(`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);
		CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB);`)
	var root []byte
	for _, b := range blobs {
		sum := sha256.Sum256(b)
		h := hex.EncodeToString(sum[:])
		_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES(?, ?)`, "agentKv:blob:"+h, b)
		root = append(root, 0x0a, 32)
		root = append(root, sum[:]...)
	}
	rsum := sha256.Sum256(root)
	rhex := hex.EncodeToString(rsum[:])
	_, _ = db.Exec(`INSERT INTO cursorDiskKV VALUES(?, ?)`, "agentKv:blob:"+rhex, root)
	_, _ = db.Exec(`INSERT INTO ItemTable VALUES('agentHost:sessionManifest', ?)`, `{"sessionId":"`+sid+`","latestRootBlobIdHex":"`+rhex+`"}`)
	_, _ = db.Exec(`INSERT INTO ItemTable VALUES('agentHost:turnModel', ?)`, `{"modelId":"`+model+`"}`)
	if title != "" {
		_, _ = db.Exec(`INSERT INTO ItemTable VALUES('agentHost:listingProjection', ?)`, `{"title":"`+title+`","updatedAtMs":1796918500000}`)
	}
	return rhex
}

func seedGemini(t *testing.T, home string) {
	t.Helper()
	pDir := filepath.Join(home, "tmp", "gemapp")
	mustMkdir(t, filepath.Join(pDir, "chats"))
	mustWriteFile(t, filepath.Join(pDir, ".project_root"), "/work/gemapp\n")
	mustWriteFile(t, filepath.Join(pDir, "chats", "session-2026-04-03T10-00-gem11111.json"), `{
	  "sessionId":"gem11111-1111-1111-1111-111111111111",
	  "startTime":"2026-04-03T10:00:00Z",
	  "lastUpdated":"2026-04-03T10:01:00Z",
	  "messages":[
	    {"id":"u1","timestamp":"2026-04-03T10:00:00Z","type":"user","content":"Tune styles"},
	    {"id":"g1","timestamp":"2026-04-03T10:00:30Z","type":"gemini","model":"gemini-3-flash-preview","content":"Styled.","tokens":{"input":20000,"output":5000,"cached":10000,"thoughts":1000}}
	  ]
	}`)
}

func seedKimi(t *testing.T, home string) {
	t.Helper()
	sum := md5.Sum([]byte("/work/kimiapp"))
	hash := hex.EncodeToString(sum[:])
	mustMkdir(t, filepath.Join(home, "sessions", hash, "kimi1111-1111-1111-1111-111111111111"))
	mustWriteFile(t, filepath.Join(home, "kimi.json"), `{"work_dirs":[{"path":"/work/kimiapp"}]}`)
	mustWriteFile(t, filepath.Join(home, "config.toml"), "default_model = \"kimi-code/kimi-for-coding\"\n")
	wire := filepath.Join(home, "sessions", hash, "kimi1111-1111-1111-1111-111111111111", "wire.jsonl")
	mustWriteFile(t, wire, ""+
		`{"timestamp":1776276000.0,"message":{"type":"TurnBegin","payload":{"user_input":[{"type":"text","text":"Audit deps"}]}}}`+"\n"+
		`{"timestamp":1776276010.0,"message":{"type":"StatusUpdate","payload":{"message_id":"m1","token_usage":{"input_other":10000,"output":2000,"input_cache_read":50000,"input_cache_creation":0}}}}`+"\n"+
		`{"timestamp":1776276015.0,"message":{"type":"ContentPart","payload":{"type":"text","text":"Audit clean."}}}`+"\n")
}

func seedOpenCode(t *testing.T, home string) {
	t.Helper()
	mustMkdir(t, home)
	db, err := sql.Open("sqlite", filepath.Join(home, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
		CREATE TABLE session_message (session_id TEXT, seq INTEGER, type TEXT, data TEXT);
	`)
	_, _ = db.Exec(`INSERT INTO session_v2 VALUES('oc111111-1111-1111-1111-111111111111','','/work/ocapp','OC Session',1776000000000,1776000010000)`)
	_, _ = db.Exec(`INSERT INTO session_message VALUES('oc111111-1111-1111-1111-111111111111',1,'user','{"text":"Fix bug","time":{"created":1776000001000}}')`)
	_, _ = db.Exec(`INSERT INTO session_message VALUES('oc111111-1111-1111-1111-111111111111',2,'assistant','{"model":{"id":"gpt-5.4"},"cost":0.05,"tokens":{"input":1000,"output":200,"cache":{"read":500,"write":0}},"time":{"created":1776000002000,"completed":1776000005000},"content":[{"type":"text","text":"Fixed."}]}')`)
	db.Close()
}

func seedOmp(t *testing.T, home string) {
	t.Helper()
	cwdDir := filepath.Join(home, "sessions", "--work-ompapp--")
	stem := filepath.Join(cwdDir, "2026-12-09T10-00-00_omp11111-1111-1111-1111-111111111111")
	mustMkdir(t, stem)
	mustWriteFile(t, stem+".jsonl", ""+
		`{"type":"title","title":"OMP Custom Title"}`+"\n"+
		`{"type":"session","id":"omp11111-1111-1111-1111-111111111111","cwd":"/work/ompapp","timestamp":"2026-12-09T10:00:00Z"}`+"\n"+
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-09T10:00:01Z","message":{"role":"user","content":"Refactor"}}`+"\n"+
		`{"type":"message","id":"a1","parentId":"u1","timestamp":"2026-12-09T10:00:05Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Done"}],"usage":{"input":500,"output":100,"cost":{"total":0.02}}}}`+"\n")
	mustWriteFile(t, filepath.Join(stem, "subagent-1.jsonl"), ""+
		`{"type":"session","id":"ompsub11-1111-1111-1111-111111111111","cwd":"/work/ompapp","timestamp":"2026-12-09T10:00:02Z"}`+"\n"+
		`{"type":"message","id":"su1","parentId":null,"timestamp":"2026-12-09T10:00:02Z","message":{"role":"user","content":"Check tests"}}`+"\n"+
		`{"type":"message","id":"sa1","parentId":"su1","timestamp":"2026-12-09T10:00:04Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"All green"}],"usage":{"input":200,"output":50,"cost":{"total":0.01}}}}`+"\n")
}

func seedDroid(t *testing.T, home string) {
	t.Helper()
	sDir := filepath.Join(home, "sessions", "droidapp")
	mustMkdir(t, sDir)
	jl := filepath.Join(sDir, "drd11111-1111-1111-1111-111111111111.jsonl")
	mustWriteFile(t, jl, ""+
		`{"type":"session_start","id":"drd11111-1111-1111-1111-111111111111","title":"Droid Task","cwd":"/work/droidapp"}`+"\n"+
		`{"type":"message","id":"m1","timestamp":"2026-12-09T12:00:00Z","message":{"role":"user","content":"Run lint"}}`+"\n"+
		`{"type":"message","id":"m2","timestamp":"2026-12-09T12:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"Lint ok."}]}}`+"\n")
	mustWriteFile(t, filepath.Join(sDir, "drd11111-1111-1111-1111-111111111111.settings.json"),
		`{"model":"claude-sonnet-4-6","tokenUsage":{"inputTokens":800,"outputTokens":100,"cacheReadTokens":400,"cacheCreationTokens":0}}`)
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}
