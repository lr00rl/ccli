// Package cline reads Cline CLI v3 sessions under ~/.cline/data/sessions/.
// Each session has <id>/<id>.json (manifest: cwd, started_at, prompt, title,
// fork metadata) and <id>/<id>.messages.json (plus optional <agent>.messages.json
// for subagents). The package only ever reads.
package cline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a Cline conversation.
const Speaker = "Cline"

// Manifest is the companion <id>.json metadata beside <id>.messages.json.
type Manifest struct {
	SessionID string `json:"session_id"`
	StartedAt string `json:"started_at"`
	Cwd       string `json:"cwd"`
	Prompt    string `json:"prompt"`
	Metadata  struct {
		Title string `json:"title"`
		Fork  *struct {
			ForkedAt string `json:"forkedAt"`
		} `json:"fork"`
	} `json:"metadata"`
}

// ReadManifest reads <dir>/<id>.json if present.
func ReadManifest(dir, id string) (Manifest, bool) {
	b, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return Manifest{}, false
	}
	var m Manifest
	if json.Unmarshal(b, &m) != nil {
		return Manifest{}, false
	}
	return m, true
}

// Parse reads one Cline messages.json file (main or subagent) and returns a
// transcript.Result.
func Parse(path, sessionID string) (transcript.Result, error) {
	res, _, err := load(path, sessionID, false)
	return res, err
}

// ReadRange reads a Cline messages.json file as conversation turns.
func ReadRange(path string) ([]conv.Turn, error) {
	_, turns, err := load(path, "", true)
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

type rawMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	TS        int64           `json:"ts"`
	ModelInfo *struct {
		ID string `json:"id"`
	} `json:"modelInfo"`
	Metrics *struct {
		Input      int64 `json:"inputTokens"`
		Output     int64 `json:"outputTokens"`
		CacheRead  int64 `json:"cacheReadTokens"`
		CacheWrite int64 `json:"cacheWriteTokens"`
	} `json:"metrics"`
}

var (
	reModeNotice = regexp.MustCompile(`(?s)<mode_notice\b[^>]*>.*?</mode_notice>`)
	reInputTag   = regexp.MustCompile(`</?(?:user_input|user_command)\b[^>]*>`)
)

func load(path, sessionID string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "cline"
	dir := filepath.Dir(path)
	dirID := filepath.Base(dir)
	if sessionID == "" {
		sessionID = dirID
	}
	var sinceMS int64
	if m, ok := ReadManifest(dir, dirID); ok {
		res.Cwd = m.Cwd
		if t := strings.TrimSpace(m.Metadata.Title); t != "" {
			res.CustomTitle = t
		}
		if m.Metadata.Fork != nil && m.Metadata.Fork.ForkedAt != "" {
			if t, err := time.Parse(time.RFC3339Nano, m.Metadata.Fork.ForkedAt); err == nil {
				sinceMS = t.UnixMilli()
			}
		}
		if t, err := time.Parse(time.RFC3339Nano, m.StartedAt); err == nil {
			ms := t.UnixMilli()
			if sinceMS == 0 || ms >= sinceMS {
				res.FirstTS = ms
			}
		}
	}

	b, err := os.ReadFile(path)
	if err != nil {
		return res, nil, err
	}
	res.Consumed = int64(len(b))
	var doc struct {
		Messages []rawMessage `json:"messages"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return res, nil, err
	}

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	callByID := map[string]*conv.Call{}

	for idx, m := range doc.Messages {
		res.Lines++
		inForkPrefix := !view && sinceMS > 0 && m.TS > 0 && m.TS < sinceMS
		if m.TS > 0 && !inForkPrefix {
			if res.FirstTS == 0 || m.TS < res.FirstTS {
				res.FirstTS = m.TS
			}
			if m.TS > res.LastTS {
				res.LastTS = m.TS
			}
			if prevTS > 0 && m.TS > prevTS {
				gap := m.TS - prevTS
				if gap < int64(transcript.ActiveGap/time.Millisecond) {
					res.ActiveMS += gap
					res.Activity[m.TS/3_600_000] += gap
					if cur > 0 {
						turnStat(&res, cur).ActiveMS += gap
					}
				}
			}
			if cur > 0 {
				st := turnStat(&res, cur)
				if m.TS > st.LastTS {
					st.LastTS = m.TS
				}
			}
			prevTS = m.TS
		}

		switch m.Role {
		case "user":
			text, imgs, results := decodeUser(m.Content)
			if view {
				for _, tr := range results {
					if c, ok := callByID[tr.toolUseID]; ok {
						c.Done = true
						c.IsError = tr.isError
						c.OutputLen = len(tr.output)
						c.Output = clipOutput(tr.output)
					}
				}
			}
			if len(results) > 0 {
				continue
			}
			clean := cleanPrompt(text)
			if clean == "" && imgs == 0 {
				continue
			}
			if !inForkPrefix || view {
				cur++
				keep := clean
				if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
					keep = string([]rune(keep)[:transcript.MaxPromptText])
				}
				res.Turns = append(res.Turns, transcript.Turn{
					Seq:    cur,
					Offset: int64(idx),
					TS:     m.TS,
					Kind:   transcript.PromptHuman,
					Text:   keep,
					Chars:  utf8.RuneCountInString(clean),
					Images: imgs,
				})
				res.TypedPrompts++
				if res.FirstPrompt == "" {
					res.FirstPrompt = clean
				}
				if name, ok := transcript.CommandName(clean); ok {
					res.Commands[name]++
				}
				if view {
					turns = append(turns, conv.Turn{
						Seq:     cur,
						Offset:  int64(idx),
						Speaker: Speaker,
						Entries: []conv.Entry{{
							Kind:   conv.KindPrompt,
							At:     msTime(m.TS),
							Text:   clean,
							Label:  transcript.PromptHuman,
							Images: imgs,
						}},
					})
				}
			}
		case "assistant":
			model := ""
			if m.ModelInfo != nil {
				model = m.ModelInfo.ID
			}
			if !inForkPrefix && m.Metrics != nil {
				uncached := max(int64(0), m.Metrics.Input-m.Metrics.CacheRead-m.Metrics.CacheWrite)
				u := transcript.Usage{
					Input:     uncached,
					Output:    m.Metrics.Output,
					CacheRead: m.Metrics.CacheRead,
					Cache5m:   m.Metrics.CacheWrite,
				}
				if u.Input+u.Output+u.CacheRead+u.Cache5m > 0 {
					res.Responses = append(res.Responses, transcript.Response{
						Key:   fmt.Sprintf("cline:%s:%d", sessionID, idx),
						TS:    m.TS,
						Model: model,
						Usage: u,
						Turn:  cur,
					})
				}
			}
			blocks := decodeAssistant(m.Content)
			t := ensureTurn(&turns, cur, int64(idx))
			for _, bl := range blocks {
				switch bl.typ {
				case "thinking":
					if view && strings.TrimSpace(bl.text) != "" {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(m.TS), Model: model, Text: bl.text})
					}
				case "text":
					if view && strings.TrimSpace(bl.text) != "" {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(m.TS), Model: model, Text: bl.text})
					}
				case "tool_use":
					if inForkPrefix {
						continue
					}
					c := &conv.Call{
						ID:      bl.id,
						Name:    bl.name,
						Input:   bl.input,
						Summary: summarizeTool(bl.name, bl.input),
					}
					if c.ID != "" {
						callByID[c.ID] = c
					}
					res.ToolCalls++
					res.Tools[bl.name]++
					if bl.name == "skills" {
						var sk struct {
							Skill string `json:"skill"`
						}
						if json.Unmarshal(bl.input, &sk) == nil && strings.TrimSpace(sk.Skill) != "" {
							res.Skills[strings.TrimSpace(sk.Skill)]++
						}
					}
					if cur > 0 {
						turnStat(&res, cur).ToolCalls++
					}
					if view {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindTool, At: msTime(m.TS), Model: model, Call: c})
					}
				}
			}
		}
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

func cleanPrompt(s string) string {
	s = reModeNotice.ReplaceAllString(s, " ")
	s = reInputTag.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

type toolRes struct {
	toolUseID string
	output    string
	isError   bool
}

func decodeUser(raw json.RawMessage) (text string, images int, results []toolRes) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", 0, nil
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, 0, nil
	}
	var arr []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ToolUseID string          `json:"tool_use_id"`
		IsError   bool            `json:"is_error"`
		Content   json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return "", 0, nil
	}
	var b strings.Builder
	for _, bl := range arr {
		switch bl.Type {
		case "text":
			if bl.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(bl.Text)
			}
		case "image":
			images++
		case "tool_result":
			var out string
			c := bytes.TrimSpace(bl.Content)
			if len(c) > 0 && c[0] == '"' {
				_ = json.Unmarshal(c, &out)
			} else if len(c) > 0 {
				var parts []struct {
					Text string `json:"text"`
				}
				if json.Unmarshal(c, &parts) == nil {
					var sb strings.Builder
					for _, p := range parts {
						if p.Text != "" {
							if sb.Len() > 0 {
								sb.WriteByte('\n')
							}
							sb.WriteString(p.Text)
						}
					}
					out = sb.String()
				} else {
					out = string(c)
				}
			}
			results = append(results, toolRes{toolUseID: bl.ToolUseID, output: out, isError: bl.IsError})
		}
	}
	return b.String(), images, results
}

type asstBlock struct {
	typ   string
	text  string
	id    string
	name  string
	input json.RawMessage
}

func decodeAssistant(raw json.RawMessage) []asstBlock {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return []asstBlock{{typ: "text", text: s}}
		}
		return nil
	}
	var arr []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return nil
	}
	out := make([]asstBlock, 0, len(arr))
	for _, bl := range arr {
		txt := bl.Text
		if bl.Type == "thinking" && bl.Thinking != "" {
			txt = bl.Thinking
		}
		out = append(out, asstBlock{typ: bl.Type, text: txt, id: bl.ID, name: bl.Name, input: bl.Input})
	}
	return out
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
		for _, k := range []string{"command", "file_path", "path", "pattern", "query", "url"} {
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
