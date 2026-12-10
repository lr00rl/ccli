// Package workbuddy reads WorkBuddy, WorkBuddy AI, and CodeBuddy Code sessions.
// Each session is a JSONL file under <dir>/projects/<slug>/<id>.jsonl (with
// optional <id>.meta.json and subagents under <id>/subagents/*.jsonl).
// Lines are OpenAI Agents SDK items (message, reasoning, function_call,
// function_call_result) plus ai-title and custom-title events.
// The package only ever reads.
package workbuddy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a WorkBuddy/CodeBuddy conversation.
const Speaker = "WorkBuddy"

type wbDetails []map[string]int64

func (d *wbDetails) UnmarshalJSON(b []byte) error {
	var list []map[string]int64
	if json.Unmarshal(b, &list) == nil {
		*d = list
		return nil
	}
	var one map[string]int64
	if json.Unmarshal(b, &one) == nil {
		*d = wbDetails{one}
	}
	return nil
}

func (d wbDetails) sum(key string) int64 {
	var n int64
	for _, m := range d {
		n += m[key]
	}
	return n
}

type rawLine struct {
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	ID           string          `json:"id"`
	Timestamp    any             `json:"timestamp"`
	Cwd          string          `json:"cwd"`
	SessionID    string          `json:"sessionId"`
	AITitle      string          `json:"aiTitle"`
	CustomTitle  string          `json:"customTitle"`
	Content      json.RawMessage `json:"content"`
	Summary      json.RawMessage `json:"summary"`
	Name         string          `json:"name"`
	CallID       string          `json:"callId"`
	Arguments    json.RawMessage `json:"arguments"`
	Output       json.RawMessage `json:"output"`
	ProviderData struct {
		MessageID    string `json:"messageId"`
		Model        string `json:"model"`
		RequestModel string `json:"requestModelId"`
		Usage        *struct {
			Input         int64     `json:"inputTokens"`
			Output        int64     `json:"outputTokens"`
			InputDetails  wbDetails `json:"inputTokensDetails"`
			OldInput      int64     `json:"input_tokens"`
			OldOutput     int64     `json:"output_tokens"`
			OldDetails    wbDetails `json:"input_tokens_details"`
			CacheWrite    int64     `json:"cacheCreationTokens"`
			OldCacheWrite int64     `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	} `json:"providerData"`
}

var (
	reScene = regexp.MustCompile(`^@[\w-]+:\S*$`)
	reQuery = regexp.MustCompile(`(?s)<user_query>(.*?)</user_query>`)
)

// Parse reads a WorkBuddy / CodeBuddy JSONL transcript and its optional meta.json.
func Parse(path, sessionID, speaker string) (transcript.Result, error) {
	res, _, err := load(path, sessionID, speaker, false)
	return res, err
}

// ReadRange reads a WorkBuddy / CodeBuddy JSONL transcript as conversation turns.
func ReadRange(path, speaker string) ([]conv.Turn, error) {
	_, turns, err := load(path, "", speaker, true)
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

func load(path, sessionID, speaker string, view bool) (transcript.Result, []conv.Turn, error) {
	if speaker == "" {
		speaker = Speaker
	}
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = strings.ToLower(strings.ReplaceAll(speaker, " ", "-"))

	// Optional companion <id>.meta.json for cwd.
	if b, err := os.ReadFile(strings.TrimSuffix(path, ".jsonl") + ".meta.json"); err == nil {
		var m struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(b, &m) == nil && m.Cwd != "" {
			res.Cwd = m.Cwd
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	var lastModel string
	callByID := map[string]*conv.Call{}
	respByMsg := map[string]int{} // messageId -> index in res.Responses (dedupe)
	respSeq := 0

	br := bufio.NewReaderSize(f, 128<<10)
	var off int64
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
		var l rawLine
		if json.Unmarshal(trimmed, &l) != nil {
			res.Skipped++
			if err == io.EOF {
				break
			}
			continue
		}
		if res.Cwd == "" && l.Cwd != "" {
			res.Cwd = l.Cwd
		}
		if sessionID == "" && l.SessionID != "" {
			sessionID = l.SessionID
		}
		if m := firstNonEmpty(l.ProviderData.Model, l.ProviderData.RequestModel); m != "" {
			lastModel = m
		}
		ts := anyTimestampMS(l.Timestamp)
		if ts > 0 {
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

		switch l.Type {
		case "custom-title":
			if t := strings.TrimSpace(l.CustomTitle); t != "" {
				res.CustomTitle = t
			}
		case "ai-title":
			if t := strings.TrimSpace(l.AITitle); t != "" {
				res.AITitle = t
			}
		case "message":
			switch l.Role {
			case "user":
				prompt, ctxParts := extractUserPrompt(l.Content)
				if prompt != "" {
					cur++
					keep := prompt
					if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
						keep = string([]rune(keep)[:transcript.MaxPromptText])
					}
					res.Turns = append(res.Turns, transcript.Turn{
						Seq:    cur,
						Offset: start,
						TS:     ts,
						Kind:   transcript.PromptHuman,
						Text:   keep,
						Chars:  utf8.RuneCountInString(prompt),
					})
					res.TypedPrompts++
					if res.FirstPrompt == "" {
						res.FirstPrompt = prompt
					}
					if name, ok := transcript.CommandName(prompt); ok {
						res.Commands[name]++
					}
					if view {
						t := conv.Turn{Seq: cur, Offset: start, Speaker: speaker}
						for _, cp := range ctxParts {
							t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindContext, At: msTime(ts), Label: "context", Text: clipOutput(cp)})
						}
						t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindPrompt, At: msTime(ts), Text: prompt, Label: transcript.PromptHuman})
						turns = append(turns, t)
					}
				}
			case "assistant":
				if view {
					t := ensureTurn(&turns, cur, start, speaker)
					for _, txt := range extractTexts(l.Content) {
						t.Entries = append(t.Entries, conv.Entry{
							Kind:  conv.KindText,
							At:    msTime(ts),
							Model: firstNonEmpty(l.ProviderData.Model, lastModel),
							Text:  txt,
						})
					}
				}
			}
		case "reasoning":
			if view {
				txt := strings.Join(extractTexts(l.Summary), "\n")
				if txt == "" {
					txt = strings.Join(extractTexts(l.Content), "\n")
				}
				if strings.TrimSpace(txt) != "" {
					ensureTurn(&turns, cur, start, speaker).Entries = append(ensureTurn(&turns, cur, start, speaker).Entries, conv.Entry{
						Kind:  conv.KindThinking,
						At:    msTime(ts),
						Model: firstNonEmpty(l.ProviderData.Model, lastModel),
						Text:  txt,
					})
				}
			}
		case "function_call":
			rawArgs := l.Arguments
			var argStr string
			if json.Unmarshal(rawArgs, &argStr) == nil && json.Valid([]byte(argStr)) {
				rawArgs = json.RawMessage(argStr)
			}
			name := firstNonEmpty(l.Name, "tool")
			c := &conv.Call{
				ID:      l.CallID,
				Name:    name,
				Input:   rawArgs,
				Summary: summarizeTool(name, rawArgs),
			}
			if c.ID != "" {
				callByID[c.ID] = c
			}
			res.ToolCalls++
			res.Tools[name]++
			if cur > 0 {
				turnStat(&res, cur).ToolCalls++
			}
			if view {
				ensureTurn(&turns, cur, start, speaker).Entries = append(ensureTurn(&turns, cur, start, speaker).Entries, conv.Entry{
					Kind:  conv.KindTool,
					At:    msTime(ts),
					Model: firstNonEmpty(l.ProviderData.Model, lastModel),
					Call:  c,
				})
			}
		case "function_call_result":
			if view {
				if c, ok := callByID[l.CallID]; ok {
					out := decodeOutput(l.Output)
					c.Done = true
					c.OutputLen = len(out)
					c.Output = clipOutput(out)
				}
			}
		}

		// Record usage (deduplicated per providerData.messageId: later line replaces earlier).
		if u := l.ProviderData.Usage; u != nil {
			in := firstPositive(u.Input, u.OldInput)
			out := firstPositive(u.Output, u.OldOutput)
			read := u.InputDetails.sum("cached_tokens") + u.OldDetails.sum("cached_tokens")
			write := firstPositive(u.CacheWrite, u.OldCacheWrite)
			uncached := max(int64(0), in-read-write)
			if uncached+out+read+write > 0 {
				model := firstNonEmpty(l.ProviderData.Model, l.ProviderData.RequestModel, lastModel)
				msgID := l.ProviderData.MessageID
				if msgID != "" {
					if idx, ok := respByMsg[msgID]; ok {
						res.Responses[idx].Model = model
						res.Responses[idx].TS = ts
						res.Responses[idx].Usage = transcript.Usage{Input: uncached, Output: out, CacheRead: read, Cache5m: write}
					} else {
						respByMsg[msgID] = len(res.Responses)
						res.Responses = append(res.Responses, transcript.Response{
							Key:   fmt.Sprintf("wb:%s:%s", sessionID, msgID),
							TS:    ts,
							Model: model,
							Usage: transcript.Usage{Input: uncached, Output: out, CacheRead: read, Cache5m: write},
							Turn:  cur,
						})
					}
				} else {
					respSeq++
					res.Responses = append(res.Responses, transcript.Response{
						Key:   fmt.Sprintf("wb:%s:%d", sessionID, respSeq),
						TS:    ts,
						Model: model,
						Usage: transcript.Usage{Input: uncached, Output: out, CacheRead: read, Cache5m: write},
						Turn:  cur,
					})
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

func extractUserPrompt(raw json.RawMessage) (prompt string, contexts []string) {
	texts := extractTexts(raw)
	var typed []string
	for _, t := range texts {
		t = strings.TrimSpace(t)
		if t == "" || reScene.MatchString(t) {
			continue
		}
		if ms := reQuery.FindAllStringSubmatch(t, -1); len(ms) > 0 {
			for _, m := range ms {
				if q := strings.TrimSpace(m[1]); q != "" {
					typed = append(typed, q)
				}
			}
			rest := strings.TrimSpace(reQuery.ReplaceAllString(t, ""))
			if rest != "" {
				contexts = append(contexts, rest)
			}
			continue
		}
		if strings.HasPrefix(t, "<") {
			contexts = append(contexts, t)
			continue
		}
		typed = append(typed, t)
	}
	return strings.Join(typed, "\n"), contexts
}

func extractTexts(raw json.RawMessage) []string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			return []string{s}
		}
		return nil
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if (b.Type == "" || b.Type == "text" || b.Type == "input_text" || b.Type == "output_text" || b.Type == "summary_text") && strings.TrimSpace(b.Text) != "" {
			out = append(out, b.Text)
		}
	}
	return out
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
	var o struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &o) == nil && o.Text != "" {
		return o.Text
	}
	return string(raw)
}

func anyTimestampMS(v any) int64 {
	switch x := v.(type) {
	case float64:
		if x <= 0 {
			return 0
		}
		if x > 1e12 {
			return int64(x)
		}
		return int64(x * 1000)
	case string:
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(x)); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

func firstPositive(vs ...int64) int64 {
	for _, v := range vs {
		if v > 0 {
			return v
		}
	}
	return 0
}

func ensureTurn(turns *[]conv.Turn, seq int, off int64, speaker string) *conv.Turn {
	if len(*turns) == 0 || (*turns)[len(*turns)-1].Seq != seq {
		*turns = append(*turns, conv.Turn{Seq: seq, Offset: off, Speaker: speaker})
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
