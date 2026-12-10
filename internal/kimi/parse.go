// Package kimi reads Kimi Code / kimi-cli sessions under ~/.kimi/sessions/.
// It supports both:
//
//  1. Python kimi-cli layout: ~/.kimi/sessions/<md5(cwd)>/<id>/wire.jsonl
//     with state.json, ~/.kimi/kimi.json (work_dirs), and optional
//     subagents/<agent>/wire.jsonl + meta.json.
//  2. TypeScript Kimi Code layout: ~/.kimi/sessions/<slug>/<id>/agents/main/wire.jsonl
//     (and agents/<agent>/wire.jsonl) with state.json and session_index.jsonl.
//
// The package only ever reads.
package kimi

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a Kimi Code conversation.
const Speaker = "Kimi"

// WorkDirMaps loads directory lookups from ~/.kimi/kimi.json and
// ~/.kimi/session_index.jsonl plus the default model from config.toml.
type HomeMeta struct {
	ByHash      map[string]string // md5(path) -> path
	BySessionID map[string]string // sessionId -> workDir (from session_index.jsonl)
	Model       string            // default model from config.toml (non-secret)
}

// ReadHomeMeta reads non-secret directory mappings and default model from a
// Kimi home directory.
func ReadHomeMeta(kimiDir string) HomeMeta {
	hm := HomeMeta{
		ByHash:      map[string]string{},
		BySessionID: map[string]string{},
	}
	if b, err := os.ReadFile(filepath.Join(kimiDir, "kimi.json")); err == nil {
		var kj struct {
			WorkDirs []struct {
				Path string `json:"path"`
			} `json:"work_dirs"`
		}
		if json.Unmarshal(b, &kj) == nil {
			for _, w := range kj.WorkDirs {
				if w.Path == "" {
					continue
				}
				sum := md5.Sum([]byte(w.Path))
				hm.ByHash[hex.EncodeToString(sum[:])] = w.Path
			}
		}
	}
	if f, err := os.Open(filepath.Join(kimiDir, "session_index.jsonl")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var row struct {
				SessionID string `json:"sessionId"`
				WorkDir   string `json:"workDir"`
			}
			if json.Unmarshal(sc.Bytes(), &row) == nil && row.SessionID != "" && row.WorkDir != "" {
				hm.BySessionID[row.SessionID] = row.WorkDir
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(kimiDir, "config.toml")); err == nil {
		hm.Model = parseDefaultModel(string(b))
	}
	return hm
}

var reDefaultModel = regexp.MustCompile(`(?m)^\s*default_model\s*=\s*"([^"]+)"`)

func parseDefaultModel(tomlText string) string {
	m := reDefaultModel.FindStringSubmatch(tomlText)
	if m == nil {
		return ""
	}
	model := strings.TrimSpace(m[1])
	if i := strings.LastIndex(model, "/"); i >= 0 && i+1 < len(model) {
		model = model[i+1:]
	}
	return model
}

// StateMeta is metadata read from a session's state.json.
type StateMeta struct {
	CustomTitle string
	Title       string
	Cwd         string
	CreatedMS   int64
	ForkedFrom  string
}

// ReadState reads state.json from a session directory.
func ReadState(sessDir string) StateMeta {
	b, err := os.ReadFile(filepath.Join(sessDir, "state.json"))
	if err != nil {
		return StateMeta{}
	}
	var st struct {
		Title         string          `json:"title"`
		TitleKind     string          `json:"titleKind"`
		IsCustomTitle *bool           `json:"isCustomTitle"`
		CustomTitle   string          `json:"customTitle"`
		CustomTitleSn string          `json:"custom_title"`
		Cwd           string          `json:"cwd"`
		WorkDir       string          `json:"workDir"`
		CreatedAt     json.RawMessage `json:"createdAt"`
		ForkedFrom    string          `json:"forkedFrom"`
	}
	if json.Unmarshal(b, &st) != nil {
		return StateMeta{}
	}
	out := StateMeta{
		Cwd:        st.Cwd,
		CreatedMS:  parseJSONTimeMS(st.CreatedAt),
		ForkedFrom: st.ForkedFrom,
	}
	if out.Cwd == "" {
		out.Cwd = st.WorkDir
	}
	switch {
	case st.Title != "" && st.IsCustomTitle != nil && *st.IsCustomTitle:
		out.CustomTitle = st.Title
	case st.Title != "" && st.TitleKind == "custom" && st.IsCustomTitle == nil:
		out.CustomTitle = st.Title
	case st.Title != "":
		out.Title = st.Title
	case st.CustomTitle != "":
		out.CustomTitle = st.CustomTitle
	case st.CustomTitleSn != "":
		out.Title = st.CustomTitleSn
	}
	return out
}

// SubagentMeta is metadata from subagents/<agent>/meta.json.
type SubagentMeta struct {
	AgentID     string `json:"agent_id"`
	SubagentTyp string `json:"subagent_type"`
	Description string `json:"description"`
	CreatedAt   any    `json:"created_at"`
}

// ReadSubagentMeta reads subagents/<agent>/meta.json if present.
func ReadSubagentMeta(subDir string) SubagentMeta {
	b, err := os.ReadFile(filepath.Join(subDir, "meta.json"))
	if err != nil {
		return SubagentMeta{}
	}
	var m SubagentMeta
	_ = json.Unmarshal(b, &m)
	return m
}

// Side carries metadata discovered outside wire.jsonl.
type Side struct {
	SessionID    string
	Cwd          string
	CustomTitle  string
	Title        string
	DefaultModel string
	CreatedMS    int64
	ForkedFrom   string
	IsSubagent   bool
}

// Parse reads a Kimi wire.jsonl file (v1.x Python CLI or v2.x Kimi Code) and
// returns a transcript.Result.
func Parse(path string, side Side) (transcript.Result, error) {
	res, _, err := parseWire(path, side, false)
	return res, err
}

// ReadRange reads a Kimi wire.jsonl file as conversation turns.
func ReadRange(path string) ([]conv.Turn, error) {
	_, turns, err := parseWire(path, Side{}, true)
	return turns, err
}

// FindTurn returns the turn with matching seq from ReadRange's result.
func FindTurn(turns []conv.Turn, _ int64, seq int) *conv.Turn {
	for i := range turns {
		if turns[i].Seq == seq {
			t := turns[i]
			return &t
		}
	}
	return nil
}

func parseWire(path string, side Side, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "kimi"
	res.Cwd = side.Cwd
	res.CustomTitle = side.CustomTitle
	res.AITitle = side.Title
	if side.CreatedMS > 0 {
		res.FirstTS = side.CreatedMS
	}
	f, err := os.Open(path)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	// Pre-scan for the last "type":"forked" line offset (Kimi Code 2.x forks copy
	// their source's wire records before appending a forked marker).
	var forkEndOff int64
	if !view {
		forkEndOff = findLastForkMarker(path)
	}

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	var respSeq int
	callByID := map[string]*conv.Call{}
	br := bufio.NewReaderSize(f, 128<<10)
	var off int64

	recordTS := func(ts int64) {
		if ts <= 0 {
			return
		}
		if res.FirstTS == 0 || ts < res.FirstTS {
			res.FirstTS = ts
		}
		if ts > res.LastTS {
			res.LastTS = ts
		}
		if prevTS > 0 && ts > prevTS {
			gap := ts - prevTS
			if gap < int64(transcript.ActiveGap/time.Millisecond) {
				res.ActiveMS += gap
				res.Activity[ts/3_600_000] += gap
				if cur > 0 {
					turnStat(&res, cur).ActiveMS += gap
				}
			}
		}
		if cur > 0 {
			st := turnStat(&res, cur)
			if ts > st.LastTS {
				st.LastTS = ts
			}
		}
		prevTS = ts
	}

	addPrompt := func(start, ts int64, text string, images int) {
		trimmed := strings.TrimSpace(text)
		if trimmed == "" && images == 0 {
			return
		}
		cur++
		keep := trimmed
		if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
			keep = string([]rune(keep)[:transcript.MaxPromptText])
		}
		res.Turns = append(res.Turns, transcript.Turn{
			Seq:    cur,
			Offset: start,
			TS:     ts,
			Kind:   transcript.PromptHuman,
			Text:   keep,
			Chars:  utf8.RuneCountInString(trimmed),
			Images: images,
		})
		res.TypedPrompts++
		if res.FirstPrompt == "" {
			res.FirstPrompt = trimmed
		}
		if name, ok := transcript.CommandName(trimmed); ok {
			res.Commands[name]++
		}
		if view {
			turns = append(turns, conv.Turn{
				Seq:     cur,
				Offset:  start,
				Speaker: Speaker,
				Entries: []conv.Entry{{
					Kind:   conv.KindPrompt,
					At:     msTime(ts),
					Text:   trimmed,
					Label:  transcript.PromptHuman,
					Images: images,
				}},
			})
		}
	}

	for {
		line, err := br.ReadBytes('\n')
		if len(line) == 0 && err != nil {
			if err == io.EOF {
				break
			}
			return res, nil, err
		}
		start := off
		off += int64(len(line))
		res.Consumed += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			if err == io.EOF {
				break
			}
			continue
		}
		res.Lines++
		// Skip pre-fork inherited usage/counts when indexing.
		inForkPrefix := !view && forkEndOff > 0 && start < forkEndOff

		// Unify both Kimi wire formats:
		//   Format A (Python kimi-cli): {"timestamp": 1776272005.87, "message": {"type": "TurnBegin", "payload": {...}}}
		//   Format B (TS Kimi Code):    {"type": "turn.prompt" | "usage.record" | "context.append_loop_event", "time": 1776...}
		var env struct {
			Type      string          `json:"type"`
			Time      int64           `json:"time"`
			Timestamp float64         `json:"timestamp"`
			Model     string          `json:"model"`
			Usage     *kimiV2Usage    `json:"usage"`
			Input     json.RawMessage `json:"input"`
			Origin    struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"origin"`
			Event   *kimiV2Event `json:"event"`
			Message *struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
				// Protocol 1.0 context.append_message fields:
				Role       string          `json:"role"`
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"toolCallId"`
			} `json:"message"`
		}
		if json.Unmarshal(trimmed, &env) != nil {
			res.Skipped++
			if err == io.EOF {
				break
			}
			continue
		}

		// ---- Format A: Python kimi-cli wire.jsonl ----
		if env.Message != nil && env.Message.Type != "" {
			ts := secToMS(env.Timestamp)
			if !inForkPrefix {
				recordTS(ts)
			}
			switch env.Message.Type {
			case "TurnBegin":
				var p struct {
					UserInput json.RawMessage `json:"user_input"`
				}
				if json.Unmarshal(env.Message.Payload, &p) == nil {
					text, imgs := extractUserInput(p.UserInput)
					if !inForkPrefix || view {
						addPrompt(start, ts, text, imgs)
					}
				}
			case "ContentPart":
				if !view {
					break
				}
				var p struct {
					Type  string `json:"type"`
					Text  string `json:"text"`
					Think string `json:"think"`
				}
				if json.Unmarshal(env.Message.Payload, &p) == nil {
					t := ensureTurn(&turns, cur, start)
					switch p.Type {
					case "think":
						if strings.TrimSpace(p.Think) != "" {
							t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Text: p.Think})
						}
					case "text":
						if strings.TrimSpace(p.Text) != "" {
							t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Text: p.Text})
						}
					}
				}
			case "ToolCall":
				if inForkPrefix {
					break
				}
				var p struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				}
				if json.Unmarshal(env.Message.Payload, &p) == nil && p.Function.Name != "" {
					rawArgs := json.RawMessage(p.Function.Arguments)
					if !json.Valid(rawArgs) {
						rawArgs, _ = json.Marshal(p.Function.Arguments)
					}
					c := &conv.Call{
						ID:      p.ID,
						Name:    p.Function.Name,
						Input:   rawArgs,
						Summary: summarizeTool(p.Function.Name, rawArgs),
					}
					if c.ID != "" {
						callByID[c.ID] = c
					}
					res.ToolCalls++
					res.Tools[c.Name]++
					if cur > 0 {
						turnStat(&res, cur).ToolCalls++
					}
					if c.ID != "" && (c.Name == "Task" || c.Name == "Agent" || c.Name == "Subagent") {
						res.Spawns = append(res.Spawns, transcript.Spawn{
							ToolUseID: c.ID,
							Tool:      c.Name,
							Turn:      cur,
						})
						if cur > 0 {
							turnStat(&res, cur).Agents++
						}
					}
					if view {
						ensureTurn(&turns, cur, start).Entries = append(ensureTurn(&turns, cur, start).Entries, conv.Entry{
							Kind: conv.KindTool, At: msTime(ts), Call: c,
						})
					}
				}
			case "ToolResult":
				if !view {
					break
				}
				var p struct {
					ToolCallID  string `json:"tool_call_id"`
					ReturnValue struct {
						IsError bool            `json:"is_error"`
						Output  json.RawMessage `json:"output"`
						Message string          `json:"message"`
					} `json:"return_value"`
				}
				if json.Unmarshal(env.Message.Payload, &p) == nil {
					if c, ok := callByID[p.ToolCallID]; ok {
						out := decodeOutput(p.ReturnValue.Output)
						if out == "" {
							out = p.ReturnValue.Message
						}
						c.Done = true
						c.IsError = p.ReturnValue.IsError
						c.OutputLen = len(out)
						c.Output = clipOutput(out)
					}
				}
			case "StatusUpdate":
				if inForkPrefix {
					break
				}
				var p struct {
					MessageID  string `json:"message_id"`
					TokenUsage *struct {
						InputOther         int64 `json:"input_other"`
						Output             int64 `json:"output"`
						InputCacheRead     int64 `json:"input_cache_read"`
						InputCacheCreation int64 `json:"input_cache_creation"`
					} `json:"token_usage"`
				}
				if json.Unmarshal(env.Message.Payload, &p) == nil && p.TokenUsage != nil {
					tu := p.TokenUsage
					if tu.InputOther+tu.Output+tu.InputCacheRead+tu.InputCacheCreation > 0 {
						respSeq++
						key := fmt.Sprintf("kimi:%s:%d", side.SessionID, respSeq)
						if p.MessageID != "" {
							key = fmt.Sprintf("kimi:%s:%s:%d", side.SessionID, p.MessageID, respSeq)
						}
						model := side.DefaultModel
						if model == "" {
							model = "kimi"
						}
						res.Responses = append(res.Responses, transcript.Response{
							Key:   key,
							TS:    ts,
							Model: model,
							Usage: transcript.Usage{
								Input:     tu.InputOther,
								Output:    tu.Output,
								CacheRead: tu.InputCacheRead,
								Cache5m:   tu.InputCacheCreation,
							},
							Turn: cur,
						})
					}
				}
			case "SubagentEvent":
				if inForkPrefix {
					break
				}
				// Link parent_tool_call_id to spawned agent_id for turn placement.
				var p struct {
					ParentToolCallID string `json:"parent_tool_call_id"`
					AgentID          string `json:"agent_id"`
				}
				if json.Unmarshal(env.Message.Payload, &p) == nil && p.ParentToolCallID != "" && p.AgentID != "" {
					if res.Targets[p.ParentToolCallID] == "" {
						res.Targets[p.ParentToolCallID] = p.AgentID
					}
				}
			}
			if err == io.EOF {
				break
			}
			continue
		}

		// ---- Format B: TypeScript Kimi Code wire.jsonl ----
		ts := env.Time
		if ts > 0 && !inForkPrefix {
			recordTS(ts)
		}
		switch env.Type {
		case "turn.prompt", "turn.steer":
			text, imgs := extractUserInput(env.Input)
			isUser := env.Origin.Kind == "user" || (side.IsSubagent && env.Origin.Kind == "system_trigger")
			if isUser {
				if !inForkPrefix || view {
					addPrompt(start, ts, text, imgs)
				}
			} else if view && strings.TrimSpace(text) != "" {
				ensureTurn(&turns, cur, start).Entries = append(ensureTurn(&turns, cur, start).Entries, conv.Entry{
					Kind: conv.KindContext, At: msTime(ts), Label: env.Origin.Kind, Text: clipOutput(text),
				})
			}
		case "usage.record":
			if inForkPrefix || env.Usage == nil {
				break
			}
			u := env.Usage.toUsage()
			if u.Input+u.Output+u.CacheRead+u.Cache5m > 0 {
				respSeq++
				model := cleanKimiModel(env.Model)
				if model == "" {
					model = side.DefaultModel
				}
				if model == "" {
					model = "kimi"
				}
				res.Responses = append(res.Responses, transcript.Response{
					Key:   fmt.Sprintf("kimi:%s:%d", side.SessionID, respSeq),
					TS:    ts,
					Model: model,
					Usage: u,
					Turn:  cur,
				})
			}
		case "context.append_loop_event":
			if env.Event == nil {
				break
			}
			e := env.Event
			switch e.Type {
			case "content.part":
				if !view || e.Part == nil {
					break
				}
				t := ensureTurn(&turns, cur, start)
				switch e.Part.Type {
				case "think":
					if strings.TrimSpace(e.Part.Think) != "" {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Text: e.Part.Think})
					}
				case "text":
					if strings.TrimSpace(e.Part.Text) != "" {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Text: e.Part.Text})
					}
				}
			case "tool.call":
				if inForkPrefix {
					break
				}
				c := &conv.Call{
					ID:      e.ToolCallID,
					Name:    e.Name,
					Input:   e.Args,
					Summary: summarizeTool(e.Name, e.Args),
				}
				if c.ID != "" {
					callByID[c.ID] = c
				}
				res.ToolCalls++
				res.Tools[e.Name]++
				if cur > 0 {
					turnStat(&res, cur).ToolCalls++
				}
				if view {
					ensureTurn(&turns, cur, start).Entries = append(ensureTurn(&turns, cur, start).Entries, conv.Entry{
						Kind: conv.KindTool, At: msTime(ts), Call: c,
					})
				}
			case "tool.result":
				if !view || e.Result == nil {
					break
				}
				if c, ok := callByID[e.ToolCallID]; ok {
					out := decodeOutput(e.Result.Output)
					c.Done = true
					c.OutputLen = len(out)
					c.Output = clipOutput(out)
				}
			}
		}
		if err == io.EOF {
			break
		}
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

type kimiV2Usage struct {
	Input           int64 `json:"input"`
	InputTokens     int64 `json:"inputTokens"`
	InputOther      int64 `json:"input_other"`
	Output          int64 `json:"output"`
	OutputTokens    int64 `json:"outputTokens"`
	CacheRead       int64 `json:"cacheRead"`
	CacheReadTokens int64 `json:"cacheReadTokens"`
	InputCacheRead  int64 `json:"input_cache_read"`
	CacheWrite      int64 `json:"cacheWrite"`
	CacheCreation   int64 `json:"input_cache_creation"`
}

func (u kimiV2Usage) toUsage() transcript.Usage {
	in := u.InputOther
	if in == 0 {
		in = u.Input
	}
	if in == 0 {
		in = u.InputTokens
	}
	out := u.Output
	if out == 0 {
		out = u.OutputTokens
	}
	cr := u.InputCacheRead
	if cr == 0 {
		cr = u.CacheRead
	}
	if cr == 0 {
		cr = u.CacheReadTokens
	}
	cw := u.CacheCreation
	if cw == 0 {
		cw = u.CacheWrite
	}
	return transcript.Usage{Input: in, Output: out, CacheRead: cr, Cache5m: cw}
}

type kimiV2Event struct {
	Type       string          `json:"type"`
	Name       string          `json:"name"`
	ToolCallID string          `json:"toolCallId"`
	Args       json.RawMessage `json:"args"`
	Part       *struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Think string `json:"think"`
	} `json:"part"`
	Result *struct {
		Output json.RawMessage `json:"output"`
	} `json:"result"`
}

func findLastForkMarker(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64<<10)
	var off, last int64
	marker := []byte(`"type":"forked"`)
	for {
		line, err := br.ReadBytes('\n')
		off += int64(len(line))
		if bytes.Contains(line, marker) {
			last = off
		}
		if err != nil {
			break
		}
	}
	return last
}

func extractUserInput(raw json.RawMessage) (string, int) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", 0
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, 0
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return "", 0
	}
	var b strings.Builder
	images := 0
	for _, x := range arr {
		switch x.Type {
		case "text", "":
			if x.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(x.Text)
			}
		case "image", "image_url":
			images++
		}
	}
	return b.String(), images
}

func decodeOutput(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil && len(parts) > 0 {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(p.Text)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	return string(raw)
}

func cleanKimiModel(m string) string {
	m = strings.TrimSpace(m)
	m = strings.TrimPrefix(m, "magpie/")
	if i := strings.LastIndex(m, "/"); i >= 0 && i+1 < len(m) {
		m = m[i+1:]
	}
	return m
}

func parseJSONTimeMS(raw json.RawMessage) int64 {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		if n > 1e12 {
			return n
		}
		return n * 1000
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func secToMS(sec float64) int64 {
	if sec <= 0 {
		return 0
	}
	if sec > 1e12 {
		return int64(sec)
	}
	return int64(sec * 1000)
}

func ensureTurn(turns *[]conv.Turn, seq int, off int64) *conv.Turn {
	if len(*turns) == 0 || (*turns)[len(*turns)-1].Seq != seq {
		*turns = append(*turns, conv.Turn{Seq: seq, Offset: off, Speaker: Speaker})
	}
	return &(*turns)[len(*turns)-1]
}

func turnStat(res *transcript.Result, seq int) *transcript.TurnStat {
	st := res.TurnStats[seq]
	if st == nil {
		st = &transcript.TurnStat{}
		res.TurnStats[seq] = st
	}
	return st
}

func summarizeTool(name string, raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range []string{"command", "path", "file_path", "pattern", "query", "url", "description"} {
			if s, ok := m[k].(string); ok && s != "" {
				s = strings.Join(strings.Fields(s), " ")
				if utf8.RuneCountInString(s) > 80 {
					s = string([]rune(s)[:80])
				}
				return name + " " + s
			}
		}
	}
	return name
}

func clipOutput(s string) string {
	if len(s) > conv.MaxOutput {
		return s[:conv.MaxOutput]
	}
	return s
}

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// Unused import guard for strconv if needed later; keep parse helpers clean.
var _ = strconv.Itoa
