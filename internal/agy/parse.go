// Package agy reads Antigravity CLI (agy) conversations under
// ~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript_full.jsonl
// and its companion conversation_summaries.db (for title, workspace_uris, and
// parent_conversation_id subagent linkage). All SQLite access uses sqlitero.
package agy

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/sqlitero"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of an Antigravity CLI conversation.
const Speaker = "Antigravity"

// Summary is one row from conversation_summaries.db.
type Summary struct {
	Title   string
	Preview string
	Cwd     string
	LastMS  int64
	Parent  string
	Kind    string
}

// ReadSummaries reads conversation_summaries.db inside an agy data dir.
func ReadSummaries(dir string) map[string]Summary {
	out := map[string]Summary{}
	dbPath := filepath.Join(dir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err != nil {
		return out
	}
	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return out
	}
	defer db.Close()

	var rows *sql.Rows
	for _, cols := range []string{
		"title, preview, workspace_uris, last_modified_time, parent_conversation_id, agent_name",
		"title, preview, workspace_uris, last_modified_time, '', ''",
		"title, '', workspace_uris, last_modified_time, '', ''",
	} {
		if rows, err = db.Query("SELECT conversation_id, " + cols + " FROM conversation_summaries"); err == nil {
			break
		}
	}
	if err != nil || rows == nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var title, preview, ws, parent, kind sql.NullString
		var last any
		if rows.Scan(&id, &title, &preview, &ws, &last, &parent, &kind) != nil || id == "" {
			continue
		}
		var uris []string
		_ = json.Unmarshal([]byte(ws.String), &uris)
		var cwd string
		for _, u := range uris {
			if cwd = fileURIFolder(u); cwd != "" {
				break
			}
		}
		out[id] = Summary{
			Title:   strings.TrimSpace(title.String),
			Preview: strings.TrimSpace(preview.String),
			Cwd:     cwd,
			LastMS:  parseAnyTimeMS(last),
			Parent:  strings.TrimSpace(parent.String),
			Kind:    strings.TrimSpace(kind.String),
		}
	}
	return out
}

func fileURIFolder(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" || u.Path == "" {
		return ""
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = strings.ToUpper(p[1:2]) + p[2:]
	}
	return p
}

// Side supplies metadata from conversation_summaries.db.
type Side struct {
	SessionID string
	Cwd       string
	Title     string
}

// Parse reads a transcript_full.jsonl file and returns a transcript.Result.
func Parse(path string, side Side) (transcript.Result, error) {
	res, _, err := load(path, side, false)
	return res, err
}

// ReadRange reads a transcript_full.jsonl file as conversation turns.
func ReadRange(path string) ([]conv.Turn, error) {
	_, turns, err := load(path, Side{}, true)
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

type stepLine struct {
	Step      *int   `json:"step_index"`
	Source    string `json:"source"`
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Content   string `json:"content"`
	Thinking  string `json:"thinking"`
	Model     string `json:"model"`
	Input     *int64 `json:"input_tokens"`
	CacheRead *int64 `json:"cache_read_tokens"`
	Output    *int64 `json:"output_tokens"`
	ToolCalls []struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"tool_calls"`
}

func load(path string, side Side, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "agy"
	res.Cwd = side.Cwd
	res.AITitle = side.Title

	f, err := os.Open(path)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	// agy can rewrite a step_index; keep the last record per step_index in
	// first-seen order.
	var order []int
	steps := map[int]stepLine{}
	br := bufio.NewReaderSize(f, 128<<10)
	for {
		line, err := br.ReadBytes('\n')
		res.Consumed += int64(len(line))
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			res.Lines++
			var l stepLine
			if json.Unmarshal(trimmed, &l) == nil && l.Step != nil {
				idx := *l.Step
				if _, exists := steps[idx]; !exists {
					order = append(order, idx)
				}
				steps[idx] = l
			} else {
				res.Skipped++
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, nil, err
		}
	}
	sort.Ints(order)

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	var pendingCalls []*conv.Call

	for _, idx := range order {
		l := steps[idx]
		ts := parseRFC3339MS(l.CreatedAt)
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

		switch {
		case l.Source == "USER_EXPLICIT" && l.Type == "USER_INPUT":
			req := extractRequest(l.Content)
			if req == "" {
				continue
			}
			cur++
			pendingCalls = nil
			keep := req
			if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
				keep = string([]rune(keep)[:transcript.MaxPromptText])
			}
			res.Turns = append(res.Turns, transcript.Turn{
				Seq:    cur,
				Offset: int64(idx),
				TS:     ts,
				Kind:   transcript.PromptHuman,
				Text:   keep,
				Chars:  utf8.RuneCountInString(req),
			})
			res.TypedPrompts++
			if res.FirstPrompt == "" {
				res.FirstPrompt = req
			}
			if name, ok := transcript.CommandName(req); ok {
				res.Commands[name]++
			}
			if view {
				turns = append(turns, conv.Turn{
					Seq:     cur,
					Offset:  int64(idx),
					Speaker: Speaker,
					Entries: []conv.Entry{{Kind: conv.KindPrompt, At: msTime(ts), Text: req, Label: transcript.PromptHuman}},
				})
			}

		case l.Source == "MODEL" && l.Type == "PLANNER_RESPONSE":
			model := l.Model
			if model == "" {
				model = "agy"
			}
			if l.Input != nil && l.Output != nil {
				var cr int64
				if l.CacheRead != nil {
					cr = *l.CacheRead
				}
				u := transcript.Usage{Input: *l.Input, Output: *l.Output, CacheRead: cr}
				if u.Input+u.Output+u.CacheRead > 0 {
					res.Responses = append(res.Responses, transcript.Response{
						Key:   fmt.Sprintf("agy:%s:%d", side.SessionID, idx),
						TS:    ts,
						Model: model,
						Usage: u,
						Turn:  cur,
					})
				}
			}
			t := ensureTurn(&turns, cur, int64(idx))
			if view && strings.TrimSpace(l.Thinking) != "" {
				t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Model: model, Text: l.Thinking})
			}
			if view && strings.TrimSpace(l.Content) != "" {
				t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Model: model, Text: l.Content})
			}
			for j, tc := range l.ToolCalls {
				id := tc.ID
				if id == "" {
					id = fmt.Sprintf("step-%d-%d", idx, j)
				}
				c := &conv.Call{
					ID:      id,
					Name:    tc.Name,
					Input:   tc.Args,
					Summary: summarizeTool(tc.Name, tc.Args),
				}
				res.ToolCalls++
				res.Tools[tc.Name]++
				if cur > 0 {
					turnStat(&res, cur).ToolCalls++
				}
				if view {
					t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindTool, At: msTime(ts), Model: model, Call: c})
					pendingCalls = append(pendingCalls, c)
				}
			}

		case l.Source == "MODEL" && l.Type == "GENERIC":
			if view && strings.TrimSpace(l.Content) != "" && len(pendingCalls) > 0 {
				c := pendingCalls[0]
				pendingCalls = pendingCalls[1:]
				c.Done = true
				c.OutputLen = len(l.Content)
				c.Output = clipOutput(l.Content)
			}
		}
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

func extractRequest(content string) string {
	_, rest, ok := strings.Cut(content, "<USER_REQUEST>")
	if !ok {
		return strings.TrimSpace(content)
	}
	req, _, _ := strings.Cut(rest, "</USER_REQUEST>")
	return strings.TrimSpace(req)
}

func parseRFC3339MS(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UnixMilli()
	}
	return 0
}

func parseAnyTimeMS(v any) int64 {
	switch x := v.(type) {
	case time.Time:
		return x.UnixMilli()
	case int64:
		if x > 1e12 {
			return x
		}
		return x * 1000
	case string:
		for _, layout := range []string{"2006-01-02 15:04:05.999999999-07:00", time.RFC3339Nano, "2006-01-02 15:04:05.999999999"} {
			if t, err := time.Parse(layout, x); err == nil {
				return t.UnixMilli()
			}
		}
	case []byte:
		return parseAnyTimeMS(string(x))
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
		for _, k := range []string{"CommandLine", "Path", "command", "file_path", "path", "pattern", "query", "url"} {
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
