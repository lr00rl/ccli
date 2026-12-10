package kimi

import (
	"crypto/md5"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/lr00rl/ccli/internal/conv"
)

func TestParsePythonWireAndV2Wire(t *testing.T) {
	home := t.TempDir()
	workPath := "/work/quant"
	sum := md5.Sum([]byte(workPath))
	hash := hex.EncodeToString(sum[:])

	if err := os.WriteFile(filepath.Join(home, "kimi.json"), []byte(`{"work_dirs":[{"path":"`+workPath+`"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("default_model = \"kimi-code/kimi-for-coding\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hm := ReadHomeMeta(home)
	if hm.ByHash[hash] != workPath || hm.Model != "kimi-for-coding" {
		t.Fatalf("HomeMeta = %+v", hm)
	}

	sessDir := filepath.Join(home, "sessions", hash, "572b2a5f-8c77-4acc-8772-7dc749c2dbdc")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wire := filepath.Join(sessDir, "wire.jsonl")
	content := "" +
		`{"type":"metadata","protocol_version":"1.9"}` + "\n" +
		`{"timestamp":1776276057.53,"message":{"type":"TurnBegin","payload":{"user_input":[{"type":"text","text":"Check git leaks"}]}}}` + "\n" +
		`{"timestamp":1776276060.03,"message":{"type":"ContentPart","payload":{"type":"think","think":"Let me check git log"}}}` + "\n" +
		`{"timestamp":1776276060.28,"message":{"type":"ToolCall","payload":{"type":"function","id":"tool_1","function":{"name":"Shell","arguments":"{\"command\":\"git log -n 5\"}"}}}}` + "\n" +
		`{"timestamp":1776276060.64,"message":{"type":"StatusUpdate","payload":{"message_id":"chatcmpl-1","token_usage":{"input_other":2000,"output":150,"input_cache_read":9000,"input_cache_creation":0}}}}` + "\n" +
		`{"timestamp":1776276060.65,"message":{"type":"ToolResult","payload":{"tool_call_id":"tool_1","return_value":{"is_error":false,"output":"abc123 init"}}}}` + "\n" +
		`{"timestamp":1776276065.00,"message":{"type":"ContentPart","payload":{"type":"text","text":"No leaks found."}}}` + "\n"
	if err := os.WriteFile(wire, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Parse(wire, Side{SessionID: "572b2a5f-8c77-4acc-8772-7dc749c2dbdc", Cwd: workPath, DefaultModel: hm.Model})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if res.TypedPrompts != 1 || res.FirstPrompt != "Check git leaks" || res.ToolCalls != 1 {
		t.Fatalf("counts mismatch: %+v", res)
	}
	if len(res.Responses) != 1 || res.Responses[0].Model != "kimi-for-coding" || res.Responses[0].Usage.Input != 2000 || res.Responses[0].Usage.CacheRead != 9000 {
		t.Fatalf("responses = %+v", res.Responses)
	}
	turns, err := ReadRange(wire)
	if err != nil || len(turns) != 1 {
		t.Fatalf("ReadRange: err=%v turns=%d", err, len(turns))
	}
	var hasThink, hasTool, hasText bool
	for _, e := range turns[0].Entries {
		switch e.Kind {
		case conv.KindThinking:
			hasThink = true
		case conv.KindTool:
			hasTool = e.Call != nil && e.Call.Done && e.Call.Output == "abc123 init"
		case conv.KindText:
			hasText = e.Text == "No leaks found."
		}
	}
	if !hasThink || !hasTool || !hasText {
		t.Fatalf("entries: think=%v tool=%v text=%v", hasThink, hasTool, hasText)
	}

	// TS Kimi Code v2 wire format with forked marker
	v2Wire := filepath.Join(home, "v2_wire.jsonl")
	v2Content := "" +
		`{"type":"turn.prompt","time":1776000001000,"origin":{"kind":"user"},"input":[{"type":"text","text":"Old parent prompt"}]}` + "\n" +
		`{"type":"usage.record","time":1776000002000,"model":"kimi-k2","usage":{"input":999,"output":99}}` + "\n" +
		`{"type":"forked","agentId":"main","time":1776000010000}` + "\n" +
		`{"type":"turn.prompt","time":1776000020000,"origin":{"kind":"user"},"input":[{"type":"text","text":"New fork prompt"}]}` + "\n" +
		`{"type":"usage.record","time":1776000025000,"model":"kimi-k2.5","usage":{"input":300,"output":50,"cacheRead":1000}}` + "\n"
	if err := os.WriteFile(v2Wire, []byte(v2Content), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := Parse(v2Wire, Side{SessionID: "fork-1", Cwd: "/work/v2"})
	if err != nil {
		t.Fatalf("Parse v2: %v", err)
	}
	if res2.TypedPrompts != 1 || res2.FirstPrompt != "New fork prompt" || len(res2.Responses) != 1 || res2.Responses[0].Usage.Input != 300 {
		t.Fatalf("v2 fork parse mismatch: prompts=%d first=%q resps=%+v", res2.TypedPrompts, res2.FirstPrompt, res2.Responses)
	}
}
