// Package gemini reads Gemini CLI sessions under ~/.gemini/tmp/<proj>/chats/.
// It supports both rewritten JSON snapshots (session-*.json) and append-only
// JSONL files (session-*.jsonl) with $set / $patch / $rewindTo records.
// The package only ever reads.
package gemini

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a Gemini CLI conversation.
const Speaker = "Gemini"

type rawToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Status    string          `json:"status"`
	Timestamp string          `json:"timestamp"`
	Args      json.RawMessage `json:"args"`
	Result    json.RawMessage `json:"result"`
}

type rawThought struct {
	Subject     string `json:"subject"`
	Description string `json:"description"`
	Timestamp   string `json:"timestamp"`
}

type rawTokens struct {
	Input    int64 `json:"input"`
	Output   int64 `json:"output"`
	Cached   int64 `json:"cached"`
	Thoughts int64 `json:"thoughts"`
	Tool     int64 `json:"tool"`
	Total    int64 `json:"total"`
}

type rawMessage struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"` // user, gemini, info, error
	Model     string          `json:"model"`
	Content   json.RawMessage `json:"content"`
	Thoughts  []rawThought    `json:"thoughts"`
	ToolCalls []rawToolCall   `json:"toolCalls"`
	Tokens    *rawTokens      `json:"tokens"`
}

type rawSession struct {
	SessionID   string       `json:"sessionId"`
	ProjectHash string       `json:"projectHash"`
	StartTime   string       `json:"startTime"`
	LastUpdated string       `json:"lastUpdated"`
	Kind        string       `json:"kind"`
	Summary     string       `json:"summary"`
	Messages    []rawMessage `json:"messages"`
}

// Header is the lightweight identity read when scanning Gemini chat files.
type Header struct {
	SessionID   string
	ProjectHash string
	Kind        string
}

// ProjectDirs loads ~/.gemini/projects.json and returns slug->path and
// sha256(path)->path maps for resolving cwd from a tmp/<dir> folder.
func ProjectDirs(geminiDir string) (bySlug, byHash map[string]string) {
	bySlug = map[string]string{}
	byHash = map[string]string{}
	b, err := os.ReadFile(filepath.Join(geminiDir, "projects.json"))
	if err != nil {
		return bySlug, byHash
	}
	var v struct {
		Projects map[string]string `json:"projects"`
	}
	if json.Unmarshal(b, &v) != nil {
		return bySlug, byHash
	}
	for absPath, slug := range v.Projects {
		if slug != "" {
			bySlug[slug] = absPath
		}
		sum := sha256.Sum256([]byte(absPath))
		byHash[hex.EncodeToString(sum[:])] = absPath
	}
	return bySlug, byHash
}

// ResolveCwd finds the working directory for a project dir under
// <geminiDir>/tmp/<name>/.
func ResolveCwd(geminiDir, projDir string, bySlug, byHash map[string]string) string {
	if b, err := os.ReadFile(filepath.Join(projDir, ".project_root")); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p
		}
	}
	name := filepath.Base(projDir)
	if p := bySlug[name]; p != "" {
		return p
	}
	if p := byHash[name]; p != "" {
		return p
	}
	// Also check ~/.gemini/history/<name>/.project_root
	if b, err := os.ReadFile(filepath.Join(geminiDir, "history", name, ".project_root")); err == nil {
		if p := strings.TrimSpace(string(b)); p != "" {
			return p
		}
	}
	return ""
}

// ReadHeader extracts sessionId from a Gemini session JSON or JSONL file.
func ReadHeader(path string) (Header, bool) {
	if strings.HasSuffix(path, ".jsonl") {
		f, err := os.Open(path)
		if err != nil {
			return Header{}, false
		}
		defer f.Close()
		br := bufio.NewReader(f)
		for i := 0; i < 8; i++ {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				var h struct {
					SessionID   string `json:"sessionId"`
					ProjectHash string `json:"projectHash"`
					Kind        string `json:"kind"`
					Set         *struct {
						SessionID string `json:"sessionId"`
					} `json:"$set"`
				}
				if json.Unmarshal(bytes.TrimSpace(line), &h) == nil {
					sid := h.SessionID
					if sid == "" && h.Set != nil {
						sid = h.Set.SessionID
					}
					if sid != "" {
						return Header{SessionID: sid, ProjectHash: h.ProjectHash, Kind: h.Kind}, true
					}
				}
			}
			if err != nil {
				break
			}
		}
		return Header{}, false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Header{}, false
	}
	var s rawSession
	if json.Unmarshal(b, &s) != nil || s.SessionID == "" {
		return Header{}, false
	}
	return Header{SessionID: s.SessionID, ProjectHash: s.ProjectHash, Kind: s.Kind}, true
}

// Parse reads a Gemini CLI session file and returns a transcript.Result.
func Parse(path, cwd string) (transcript.Result, error) {
	res, _, err := load(path, cwd, false)
	return res, err
}

// ReadRange reads a Gemini CLI session file as conversation turns.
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

func load(path, cwd string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "gemini"
	res.Cwd = cwd

	var sess rawSession
	if strings.HasSuffix(path, ".jsonl") {
		var err error
		var consumed int64
		sess, consumed, err = readJSONL(path)
		if err != nil {
			return res, nil, err
		}
		res.Consumed = consumed
	} else {
		b, err := os.ReadFile(path)
		if err != nil {
			return res, nil, err
		}
		res.Consumed = int64(len(b))
		if err := json.Unmarshal(b, &sess); err != nil {
			return res, nil, err
		}
	}
	if sess.Summary != "" {
		res.Summary = strings.TrimSpace(sess.Summary)
	}
	if ts := parseTimeMS(sess.StartTime); ts > 0 {
		res.FirstTS = ts
	}
	if ts := parseTimeMS(sess.LastUpdated); ts > 0 {
		res.LastTS = ts
	}

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	for idx, m := range sess.Messages {
		res.Lines++
		ts := parseTimeMS(m.Timestamp)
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

		switch m.Type {
		case "user":
			text, images, isToolResp := decodeUserContent(m.Content)
			if isToolResp || strings.TrimSpace(text) == "" && images == 0 {
				continue
			}
			cur++
			keep := text
			if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
				keep = string([]rune(keep)[:transcript.MaxPromptText])
			}
			res.Turns = append(res.Turns, transcript.Turn{
				Seq:    cur,
				Offset: int64(idx),
				TS:     ts,
				Kind:   transcript.PromptHuman,
				Text:   keep,
				Chars:  utf8.RuneCountInString(text),
				Images: images,
			})
			res.TypedPrompts++
			if res.FirstPrompt == "" {
				res.FirstPrompt = text
			}
			if name, ok := transcript.CommandName(text); ok {
				res.Commands[name]++
			}
			if view {
				turns = append(turns, conv.Turn{
					Seq:     cur,
					Offset:  int64(idx),
					Speaker: Speaker,
					Entries: []conv.Entry{{
						Kind:   conv.KindPrompt,
						At:     msTime(ts),
						Text:   text,
						Label:  transcript.PromptHuman,
						Images: images,
					}},
				})
			}

		case "gemini":
			if m.Tokens != nil {
				// Gemini's tokens.input includes tokens.cached; output does not include thoughts.
				uncached := max(int64(0), m.Tokens.Input-m.Tokens.Cached)
				outTok := m.Tokens.Output + m.Tokens.Thoughts
				if uncached+outTok+m.Tokens.Cached > 0 {
					key := "gemini:" + sess.SessionID + ":" + m.ID
					if m.ID == "" {
						key = "gemini:" + sess.SessionID + ":" + time.UnixMilli(ts).UTC().Format("150405.000")
					}
					res.Responses = append(res.Responses, transcript.Response{
						Key:   key,
						TS:    ts,
						Model: m.Model,
						Usage: transcript.Usage{
							Input:     uncached,
							Output:    outTok,
							CacheRead: m.Tokens.Cached,
						},
						Turn: cur,
					})
				}
			}
			t := ensureTurn(&turns, cur, int64(idx))
			if view {
				for _, th := range m.Thoughts {
					var tb strings.Builder
					if th.Subject != "" {
						tb.WriteString("**")
						tb.WriteString(th.Subject)
						tb.WriteString("**\n")
					}
					tb.WriteString(th.Description)
					if txt := strings.TrimSpace(tb.String()); txt != "" {
						t.Entries = append(t.Entries, conv.Entry{
							Kind:  conv.KindThinking,
							At:    msTime(parseTimeMS(th.Timestamp)),
							Model: m.Model,
							Text:  txt,
						})
					}
				}
				if text := decodeGeminiText(m.Content); strings.TrimSpace(text) != "" {
					t.Entries = append(t.Entries, conv.Entry{
						Kind:  conv.KindText,
						At:    msTime(ts),
						Model: m.Model,
						Text:  text,
					})
				}
			}
			for _, tc := range m.ToolCalls {
				res.ToolCalls++
				res.Tools[tc.Name]++
				if cur > 0 {
					turnStat(&res, cur).ToolCalls++
				}
				if view {
					out := decodeToolResult(tc.Result)
					c := &conv.Call{
						ID:        tc.ID,
						Name:      tc.Name,
						Input:     tc.Args,
						Summary:   summarizeTool(tc.Name, tc.Args),
						Output:    clipOutput(out),
						OutputLen: len(out),
						Done:      tc.Status != "" || out != "",
						IsError:   tc.Status == "error" || tc.Status == "failed" || tc.Status == "cancelled",
					}
					t.Entries = append(t.Entries, conv.Entry{
						Kind:  conv.KindTool,
						At:    msTime(parseTimeMS(tc.Timestamp)),
						Model: m.Model,
						Call:  c,
					})
				}
			}

		case "info", "error":
			if view {
				if txt := decodeGeminiText(m.Content); strings.TrimSpace(txt) != "" {
					ensureTurn(&turns, cur, int64(idx)).Entries = append(ensureTurn(&turns, cur, int64(idx)).Entries, conv.Entry{
						Kind:  conv.KindNotice,
						At:    msTime(ts),
						Label: m.Type,
						Text:  txt,
					})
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

func readJSONL(path string) (rawSession, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return rawSession{}, 0, err
	}
	defer f.Close()
	var sess rawSession
	order := []string{}
	byID := map[string]*rawMessage{}
	put := func(m rawMessage) {
		if m.ID == "" {
			return
		}
		if byID[m.ID] == nil {
			order = append(order, m.ID)
		}
		cp := m
		byID[m.ID] = &cp
	}
	var applyLine func(b []byte)
	applyLine = func(b []byte) {
		var o struct {
			SessionID   string       `json:"sessionId"`
			ProjectHash string       `json:"projectHash"`
			StartTime   string       `json:"startTime"`
			LastUpdated string       `json:"lastUpdated"`
			Summary     string       `json:"summary"`
			Messages    []rawMessage `json:"messages"`
			Set         *rawSession  `json:"$set"`
			Rewind      string       `json:"$rewindTo"`
			Patch       *struct {
				ID        string          `json:"id"`
				Content   json.RawMessage `json:"content"`
				ToolCalls []struct {
					ID     string          `json:"id"`
					Result json.RawMessage `json:"result"`
					Status string          `json:"status"`
				} `json:"toolCalls"`
				Updates   []json.RawMessage `json:"updates"`
				RemoveIDs []string          `json:"removeIds"`
				OrderIDs  []string          `json:"orderIds"`
			} `json:"$patch"`
		}
		if json.Unmarshal(b, &o) != nil {
			return
		}
		if o.SessionID != "" {
			sess.SessionID = o.SessionID
		}
		if o.ProjectHash != "" {
			sess.ProjectHash = o.ProjectHash
		}
		if o.StartTime != "" {
			sess.StartTime = o.StartTime
		}
		if o.LastUpdated != "" {
			sess.LastUpdated = o.LastUpdated
		}
		if o.Summary != "" {
			sess.Summary = o.Summary
		}
		for _, m := range o.Messages {
			put(m)
		}
		if o.Set != nil {
			if o.Set.SessionID != "" {
				sess.SessionID = o.Set.SessionID
			}
			if o.Set.StartTime != "" {
				sess.StartTime = o.Set.StartTime
			}
			if o.Set.LastUpdated != "" {
				sess.LastUpdated = o.Set.LastUpdated
			}
			if o.Set.Messages != nil {
				byID = map[string]*rawMessage{}
				order = nil
				for _, m := range o.Set.Messages {
					put(m)
				}
			}
		}
		if o.Rewind != "" {
			for i, id := range order {
				if id == o.Rewind {
					for _, rm := range order[i+1:] {
						delete(byID, rm)
					}
					order = order[:i+1]
					break
				}
			}
		}
		if p := o.Patch; p != nil {
			if m := byID[p.ID]; m != nil {
				if p.Content != nil {
					m.Content = p.Content
				}
				for _, tc := range p.ToolCalls {
					for i := range m.ToolCalls {
						if m.ToolCalls[i].ID == tc.ID {
							if tc.Result != nil {
								m.ToolCalls[i].Result = tc.Result
							}
							if tc.Status != "" {
								m.ToolCalls[i].Status = tc.Status
							}
						}
					}
				}
			}
			for _, u := range p.Updates {
				wrapped, _ := json.Marshal(map[string]json.RawMessage{"$patch": u})
				applyLine(wrapped)
			}
			for _, id := range p.RemoveIDs {
				delete(byID, id)
			}
			if len(p.OrderIDs) > 0 {
				inOrder := map[string]bool{}
				for _, id := range p.OrderIDs {
					inOrder[id] = true
				}
				var keep []string
				for _, id := range order {
					if byID[id] != nil && !inOrder[id] {
						keep = append(keep, id)
					}
				}
				for _, id := range p.OrderIDs {
					if byID[id] != nil {
						keep = append(keep, id)
					}
				}
				order = keep
			}
		}
		var m rawMessage
		if json.Unmarshal(b, &m) == nil && m.ID != "" && m.Type != "" {
			put(m)
		}
	}

	br := bufio.NewReaderSize(f, 128<<10)
	var consumed int64
	for {
		line, err := br.ReadBytes('\n')
		consumed += int64(len(line))
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			applyLine(trimmed)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return rawSession{}, consumed, err
		}
	}
	for _, id := range order {
		if m := byID[id]; m != nil {
			sess.Messages = append(sess.Messages, *m)
		}
	}
	return sess, consumed, nil
}

func decodeUserContent(raw json.RawMessage) (text string, images int, isToolResp bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", 0, false
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, 0, false
	}
	var parts []struct {
		Text             string          `json:"text"`
		InlineData       json.RawMessage `json:"inlineData"`
		FunctionResponse json.RawMessage `json:"functionResponse"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return "", 0, false
	}
	var b strings.Builder
	for _, p := range parts {
		if len(p.FunctionResponse) > 0 {
			isToolResp = true
		}
		if len(p.InlineData) > 0 {
			images++
		}
		if p.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		}
	}
	return b.String(), images, isToolResp
}

func decodeGeminiText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	t, _, _ := decodeUserContent(raw)
	return t
}

func decodeToolResult(raw json.RawMessage) string {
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
	var arr []struct {
		FunctionResponse *struct {
			Response struct {
				Output string `json:"output"`
				Error  string `json:"error"`
			} `json:"response"`
		} `json:"functionResponse"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var parts []string
		for _, item := range arr {
			if item.FunctionResponse != nil {
				if item.FunctionResponse.Response.Output != "" {
					parts = append(parts, item.FunctionResponse.Response.Output)
				}
				if item.FunctionResponse.Response.Error != "" {
					parts = append(parts, item.FunctionResponse.Response.Error)
				}
			} else if item.Text != "" {
				parts = append(parts, item.Text)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
	}
	return string(raw)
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
		for _, k := range []string{"command", "file_path", "path", "pattern", "query", "url", "description"} {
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
