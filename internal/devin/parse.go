// Package devin reads Devin CLI sessions from either:
//   - <dir>/sessions.db (SQLite: sessions + message_nodes tables)
//   - <dir>/sessions/<id>/log.jsonl + meta.json (file store mode)
//
// All SQLite access uses sqlitero so no -wal/-shm sidecars are created.
package devin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/sqlitero"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a Devin CLI conversation.
const Speaker = "Devin"

// SessionHead is one discovered Devin CLI session.
type SessionHead struct {
	ID       string
	Cwd      string
	Title    string
	LastMS   int64
	Size     int64
	HeadHash string
	Path     string // "<db>#<id>" or ".../sessions/<id>/log.jsonl"
}

var dbGate sync.Mutex

// Split separates a DB session path "<db>#<id>".
func Split(path string) (dbPath, id string, ok bool) {
	if strings.HasSuffix(path, ".jsonl") {
		return "", "", false
	}
	i := strings.LastIndex(path, "#")
	if i <= 0 || i == len(path)-1 {
		return "", "", false
	}
	return path[:i], path[i+1:], true
}

// List discovers Devin sessions inside dir (typically ~/.local/share/devin/cli).
// When a session exists in both log.jsonl and sessions.db, the newer one wins.
func List(dir string) ([]SessionHead, error) {
	byID := map[string]SessionHead{}
	put := func(h SessionHead) {
		if prev, ok := byID[h.ID]; !ok || h.LastMS > prev.LastMS {
			byID[h.ID] = h
		}
	}

	// File store: sessions/<id>/log.jsonl
	if ents, err := os.ReadDir(filepath.Join(dir, "sessions")); err == nil {
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			p := filepath.Join(dir, "sessions", e.Name(), "log.jsonl")
			st, err := os.Stat(p)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			h := SessionHead{
				ID:     e.Name(),
				LastMS: st.ModTime().UnixMilli(),
				Size:   st.Size(),
				Path:   p,
			}
			if mb, err := os.ReadFile(filepath.Join(filepath.Dir(p), "meta.json")); err == nil {
				var m struct {
					Cwd   string `json:"working_directory"`
					Title string `json:"title"`
				}
				if json.Unmarshal(mb, &m) == nil {
					h.Cwd, h.Title = m.Cwd, m.Title
				}
			}
			put(h)
		}
	}

	// SQLite store: sessions.db
	dbPath := filepath.Join(dir, "sessions.db")
	if st, err := os.Stat(dbPath); err == nil && st.Mode().IsRegular() {
		dbGate.Lock()
		db, err := sqlitero.Open(dbPath)
		if err == nil {
			rows, qerr := db.Query(`SELECT s.id, COALESCE(s.working_directory, ''), COALESCE(s.title, ''),
				COALESCE(s.last_activity_at, 0), COUNT(m.row_id), COALESCE(MAX(m.row_id), 0)
				FROM sessions s LEFT JOIN message_nodes m ON m.session_id = s.id GROUP BY s.id`)
			if qerr == nil {
				for rows.Next() {
					var id, cwd, title string
					var lastSec, cnt, top int64
					if rows.Scan(&id, &cwd, &title, &lastSec, &cnt, &top) != nil || id == "" {
						continue
					}
					lastMS := lastSec * 1000
					if lastSec > 1e12 {
						lastMS = lastSec
					}
					put(SessionHead{
						ID:       id,
						Cwd:      cwd,
						Title:    title,
						LastMS:   lastMS,
						Size:     cnt,
						HeadHash: fmt.Sprintf("%d:%d:%d", cnt, top, lastMS),
						Path:     dbPath + "#" + id,
					})
				}
				rows.Close()
			}
			db.Close()
		}
		dbGate.Unlock()
	}

	out := make([]SessionHead, 0, len(byID))
	for _, h := range byID {
		out = append(out, h)
	}
	return out, nil
}

// Parse reads one Devin CLI session and returns a transcript.Result.
func Parse(path string) (transcript.Result, error) {
	res, _, err := load(path, false)
	return res, err
}

// ReadRange reads one Devin CLI session as conversation turns.
func ReadRange(path string) ([]conv.Turn, error) {
	_, turns, err := load(path, true)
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

type chatMsg struct {
	ID        string          `json:"message_id"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolCalls []struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
	} `json:"tool_calls"`
	Metadata struct {
		UserInput bool   `json:"is_user_input"`
		RequestID string `json:"request_id"`
		Model     string `json:"generation_model"`
		CreatedAt string `json:"created_at"`
		Metrics   *struct {
			Input      int64 `json:"input_tokens"`
			Output     int64 `json:"output_tokens"`
			CacheRead  int64 `json:"cache_read_tokens"`
			CacheWrite int64 `json:"cache_creation_tokens"`
		} `json:"metrics"`
	} `json:"metadata"`
}

func load(path string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "devin"
	var sessionID, cwd, title string
	var rawMsgs [][]byte

	if dbPath, sid, ok := Split(path); ok {
		sessionID = sid
		dbGate.Lock()
		db, err := sqlitero.Open(dbPath)
		if err != nil {
			dbGate.Unlock()
			return res, nil, err
		}
		_ = db.QueryRow(`SELECT COALESCE(working_directory,''), COALESCE(title,'') FROM sessions WHERE id=?`, sid).Scan(&cwd, &title)
		rows, err := db.Query(`SELECT chat_message FROM message_nodes WHERE session_id=? ORDER BY row_id`, sid)
		if err == nil {
			for rows.Next() {
				var b []byte
				if rows.Scan(&b) == nil {
					rawMsgs = append(rawMsgs, append([]byte(nil), b...))
				}
			}
			rows.Close()
		}
		db.Close()
		dbGate.Unlock()
	} else {
		sessionID = filepath.Base(filepath.Dir(path))
		if mb, err := os.ReadFile(filepath.Join(filepath.Dir(path), "meta.json")); err == nil {
			var m struct {
				Cwd   string `json:"working_directory"`
				Title string `json:"title"`
			}
			if json.Unmarshal(mb, &m) == nil {
				cwd, title = m.Cwd, m.Title
			}
		}
		f, err := os.Open(path)
		if err != nil {
			return res, nil, err
		}
		br := bufio.NewReaderSize(f, 128<<10)
		for {
			line, err := br.ReadBytes('\n')
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				var wrap struct {
					Kind string `json:"kind"`
					Node struct {
						Message json.RawMessage `json:"message"`
					} `json:"node"`
				}
				if json.Unmarshal(trimmed, &wrap) == nil && wrap.Kind == "node" && len(wrap.Node.Message) > 0 {
					rawMsgs = append(rawMsgs, append([]byte(nil), wrap.Node.Message...))
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				f.Close()
				return res, nil, err
			}
		}
		f.Close()
	}

	res.Cwd = cwd
	res.AITitle = strings.TrimSpace(title)

	seenMsg := map[string]bool{}
	seenReq := map[string]bool{}
	var turns []conv.Turn
	cur := 0
	var prevTS int64

	for idx, raw := range rawMsgs {
		res.Lines++
		res.Consumed += int64(len(raw))
		var m chatMsg
		if json.Unmarshal(raw, &m) != nil {
			res.Skipped++
			continue
		}
		if m.ID != "" {
			if seenMsg[m.ID] {
				continue
			}
			seenMsg[m.ID] = true
		}
		ts := parseRFC3339MS(m.Metadata.CreatedAt)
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

		switch m.Role {
		case "user":
			text := decodeText(m.Content)
			if !m.Metadata.UserInput || strings.TrimSpace(text) == "" {
				continue
			}
			trimmed := strings.TrimSpace(text)
			cur++
			keep := trimmed
			if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
				keep = string([]rune(keep)[:transcript.MaxPromptText])
			}
			res.Turns = append(res.Turns, transcript.Turn{
				Seq:    cur,
				Offset: int64(idx),
				TS:     ts,
				Kind:   transcript.PromptHuman,
				Text:   keep,
				Chars:  utf8.RuneCountInString(trimmed),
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
					Offset:  int64(idx),
					Speaker: Speaker,
					Entries: []conv.Entry{{Kind: conv.KindPrompt, At: msTime(ts), Text: trimmed, Label: transcript.PromptHuman}},
				})
			}

		case "assistant":
			if mt := m.Metadata.Metrics; mt != nil && (m.Metadata.RequestID == "" || !seenReq[m.Metadata.RequestID]) {
				if m.Metadata.RequestID != "" {
					seenReq[m.Metadata.RequestID] = true
				}
				u := transcript.Usage{
					Input:     mt.Input,
					Output:    mt.Output,
					CacheRead: mt.CacheRead,
					Cache5m:   mt.CacheWrite,
				}
				if u.Input+u.Output+u.CacheRead+u.Cache5m > 0 {
					reqKey := m.Metadata.RequestID
					if reqKey == "" {
						reqKey = fmt.Sprintf("%d", idx)
					}
					res.Responses = append(res.Responses, transcript.Response{
						Key:   fmt.Sprintf("devin:%s:%s", sessionID, reqKey),
						TS:    ts,
						Model: m.Metadata.Model,
						Usage: u,
						Turn:  cur,
					})
				}
			}
			t := ensureTurn(&turns, cur, int64(idx))
			if view {
				if text := strings.TrimSpace(decodeText(m.Content)); text != "" {
					t.Entries = append(t.Entries, conv.Entry{
						Kind:  conv.KindText,
						At:    msTime(ts),
						Model: m.Metadata.Model,
						Text:  text,
					})
				}
			}
			for j, tc := range m.ToolCalls {
				if tc.Name == "" {
					continue
				}
				id := tc.ID
				if id == "" {
					id = fmt.Sprintf("tc-%d-%d", idx, j)
				}
				res.ToolCalls++
				res.Tools[tc.Name]++
				if cur > 0 {
					turnStat(&res, cur).ToolCalls++
				}
				if view {
					rawArgs := tc.Args
					var s string
					if json.Unmarshal(rawArgs, &s) == nil && json.Valid([]byte(s)) {
						rawArgs = json.RawMessage(s)
					}
					t.Entries = append(t.Entries, conv.Entry{
						Kind:  conv.KindTool,
						At:    msTime(ts),
						Model: m.Metadata.Model,
						Call: &conv.Call{
							ID:      id,
							Name:    tc.Name,
							Input:   rawArgs,
							Summary: summarizeTool(tc.Name, rawArgs),
						},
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

func decodeText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var arr []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &arr) == nil {
		var sb strings.Builder
		for _, p := range arr {
			if p.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(p.Text)
			}
		}
		return sb.String()
	}
	return ""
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

func msTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}
