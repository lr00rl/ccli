// Package droid reads Factory Droid sessions under ~/.factory/sessions/.
// A session consists of <id>.jsonl (starting with a session_start event and
// followed by Anthropic-style message events) and optional <id>.settings.json
// holding the model and running tokenUsage total.
// The package only ever reads.
package droid

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a Droid conversation.
const Speaker = "Droid"

// StartHeader is the session_start first line of a Droid JSONL transcript.
type StartHeader struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Cwd     string `json:"cwd"`
	LastCwd string `json:"lastCwd"`
	Parent  string `json:"parent"`
	Calling string `json:"callingSessionId"`
	Forked  string `json:"forkedAtMessageId"`
}

// ReadHeader reads line 0 (session_start) of a Droid transcript.
func ReadHeader(path string) (StartHeader, bool) {
	f, err := os.Open(path)
	if err != nil {
		return StartHeader{}, false
	}
	defer f.Close()
	br := bufio.NewReader(f)
	line, err := br.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return StartHeader{}, false
	}
	var v struct {
		Type string `json:"type"`
		StartHeader
	}
	if json.Unmarshal(bytes.TrimSpace(line), &v) != nil || v.Type != "session_start" {
		return StartHeader{}, false
	}
	if v.ID == "" {
		v.ID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if v.Cwd == "" {
		v.Cwd = v.LastCwd
	}
	return v.StartHeader, true
}

// SettingsPath returns the companion .settings.json path for a Droid transcript.
func SettingsPath(jsonlPath string) string {
	return strings.TrimSuffix(jsonlPath, ".jsonl") + ".settings.json"
}

// Parse reads a Droid transcript and its companion settings.json.
func Parse(path string) (transcript.Result, error) {
	res, _, err := parseFile(path, false)
	return res, err
}

// ReadRange reads a Droid transcript as conversation turns.
func ReadRange(path string) ([]conv.Turn, error) {
	_, turns, err := parseFile(path, true)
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

func parseFile(path string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "droid"

	f, err := os.Open(path)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	var forkedAt string
	var turns []conv.Turn
	cur := 0
	var prevTS int64
	callByID := map[string]*conv.Call{}

	br := bufio.NewReaderSize(f, 128<<10)
	var off int64
	pastFork := true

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
		var ev struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			Timestamp string `json:"timestamp"`
			Title     string `json:"title"`
			Cwd       string `json:"cwd"`
			LastCwd   string `json:"lastCwd"`
			Calling   string `json:"callingSessionId"`
			Forked    string `json:"forkedAtMessageId"`
			Message   struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(trimmed, &ev) != nil {
			res.Skipped++
			if err == io.EOF {
				break
			}
			continue
		}
		if ev.Type == "session_start" {
			if ev.ID != "" {
				sessionID = ev.ID
			}
			if ev.Cwd != "" {
				res.Cwd = ev.Cwd
			} else if ev.LastCwd != "" {
				res.Cwd = ev.LastCwd
			}
			if ev.Title != "" {
				res.AITitle = strings.TrimSpace(ev.Title)
			}
			if ev.Forked != "" {
				forkedAt = ev.Forked
				pastFork = false
			}
			if err == io.EOF {
				break
			}
			continue
		}
		if ev.Type != "message" {
			if err == io.EOF {
				break
			}
			continue
		}

		ts := parseTimeMS(ev.Timestamp)
		if ts > 0 && (pastFork || view) {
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

		switch ev.Message.Role {
		case "user":
			text, imgs, results := decodeBlocks(ev.Message.Content)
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
			if len(results) == 0 && (strings.TrimSpace(text) != "" || imgs > 0) {
				trimmedText := strings.TrimSpace(text)
				cur++
				keep := trimmedText
				if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
					keep = string([]rune(keep)[:transcript.MaxPromptText])
				}
				res.Turns = append(res.Turns, transcript.Turn{
					Seq:    cur,
					Offset: start,
					TS:     ts,
					Kind:   transcript.PromptHuman,
					Text:   keep,
					Chars:  utf8.RuneCountInString(trimmedText),
					Images: imgs,
				})
				res.TypedPrompts++
				if res.FirstPrompt == "" {
					res.FirstPrompt = trimmedText
				}
				if name, ok := transcript.CommandName(trimmedText); ok {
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
							Text:   trimmedText,
							Label:  transcript.PromptHuman,
							Images: imgs,
						}},
					})
				}
			}
		case "assistant":
			blocks := decodeAssistantBlocks(ev.Message.Content)
			t := ensureTurn(&turns, cur, start)
			for _, bl := range blocks {
				switch bl.typ {
				case "thinking":
					if view && strings.TrimSpace(bl.text) != "" {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Text: bl.text})
					}
				case "text":
					if view && strings.TrimSpace(bl.text) != "" {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Text: bl.text})
					}
				case "tool_use":
					if !pastFork && !view {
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
					if cur > 0 {
						turnStat(&res, cur).ToolCalls++
					}
					if view {
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindTool, At: msTime(ts), Call: c})
					}
				}
			}
		}

		if !pastFork && ev.ID == forkedAt {
			pastFork = true
		}
		if err == io.EOF {
			break
		}
	}

	// Read companion <id>.settings.json for model and session token totals.
	if b, err := os.ReadFile(SettingsPath(path)); err == nil {
		var st struct {
			Model      string `json:"model"`
			TokenUsage *struct {
				Input      int64 `json:"inputTokens"`
				Output     int64 `json:"outputTokens"`
				CacheWrite int64 `json:"cacheCreationTokens"`
				CacheRead  int64 `json:"cacheReadTokens"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(b, &st) == nil {
			ts := res.LastTS
			if ts == 0 {
				ts = res.FirstTS
			}
			if st.TokenUsage != nil {
				u := transcript.Usage{
					Input:     st.TokenUsage.Input,
					Output:    st.TokenUsage.Output,
					CacheRead: st.TokenUsage.CacheRead,
					Cache5m:   st.TokenUsage.CacheWrite,
				}
				if u.Input+u.Output+u.CacheRead+u.Cache5m > 0 {
					res.Responses = append(res.Responses, transcript.Response{
						Key:   fmt.Sprintf("droid:%s:total", sessionID),
						TS:    ts,
						Model: st.Model,
						Usage: u,
						Turn:  max(1, cur),
					})
				}
			} else if st.Model != "" {
				res.Responses = append(res.Responses, transcript.Response{
					Key:    fmt.Sprintf("droid:%s:model", sessionID),
					TS:     ts,
					Model:  st.Model,
					Turn:   max(1, cur),
					Marker: true,
				})
			}
		}
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

type toolRes struct {
	toolUseID string
	output    string
	isError   bool
}

func decodeBlocks(raw json.RawMessage) (text string, images int, results []toolRes) {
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

func decodeAssistantBlocks(raw json.RawMessage) []asstBlock {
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

func parseTimeMS(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli()
	}
	return 0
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
