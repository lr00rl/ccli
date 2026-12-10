// Package opencode reads OpenCode sessions from opencode.db (both v1
// session/message/part tables and OpenCode 2 session_v2/session_message tables)
// as well as legacy JSON files under storage/session/.
// It opens opencode.db via sqlitero so no -wal/-shm sidecar is ever created.
package opencode

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/sqlitero"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of an OpenCode conversation.
const Speaker = "OpenCode"

// SessionHead is the lightweight listing row for an OpenCode session.
type SessionHead struct {
	ID       string
	ParentID string
	Cwd      string
	Title    string
	Created  int64
	Updated  int64
	MsgCount int64
	Path     string // "<db>#<id>" for DB sessions, or path to storage/session/.../<id>.json
	IsV2     bool
}

var dbGate sync.Mutex

// DBPath returns the path to opencode.db inside dir (respecting OPENCODE_DB
// for OpenCode; ZCode keeps its database at <dir>/cli/db/db.sqlite).
func DBPath(dir string) string {
	zdb := filepath.Join(dir, "cli", "db", "db.sqlite")
	if st, err := os.Stat(zdb); err == nil && st.Mode().IsRegular() {
		return zdb
	}
	if p := os.Getenv("OPENCODE_DB"); p != "" && p != ":memory:" {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	return filepath.Join(dir, "opencode.db")
}

// Split splits an indexed DB session path "<db>#<sessionID>".
func Split(path string) (dbPath, id string, ok bool) {
	i := strings.LastIndex(path, "#")
	if i <= 0 || i == len(path)-1 {
		return "", "", false
	}
	return path[:i], path[i+1:], true
}

// List discovers all OpenCode sessions in dir (opencode.db preferred over storage/).
func List(dir string) ([]SessionHead, error) {
	dbPath := DBPath(dir)
	if st, err := os.Stat(dbPath); err == nil && st.Mode().IsRegular() {
		return listDB(dbPath)
	}
	return listFiles(dir)
}

func listDB(dbPath string) ([]SessionHead, error) {
	dbGate.Lock()
	defer dbGate.Unlock()
	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	hasV2 := tableExists(db, "session_v2") && tableExists(db, "session_message")
	hasV1 := tableExists(db, "session") && tableExists(db, "message")
	seen := map[string]bool{}
	var out []SessionHead

	if hasV2 {
		rows, err := db.Query(`SELECT s.id, COALESCE(s.parent_id, ''), COALESCE(s.directory, ''), COALESCE(s.title, ''),
			COALESCE(s.time_created, 0), COALESCE(s.time_updated, 0),
			(SELECT COUNT(*) FROM session_message m WHERE m.session_id = s.id)
			FROM session_v2 s`)
		if err == nil {
			for rows.Next() {
				var h SessionHead
				if rows.Scan(&h.ID, &h.ParentID, &h.Cwd, &h.Title, &h.Created, &h.Updated, &h.MsgCount) == nil && h.ID != "" {
					h.Path = dbPath + "#" + h.ID
					h.IsV2 = true
					seen[h.ID] = true
					out = append(out, h)
				}
			}
			rows.Close()
		}
	}
	if hasV1 {
		rows, err := db.Query(`SELECT s.id, COALESCE(s.parent_id, ''), COALESCE(s.directory, ''), COALESCE(s.title, ''),
			COALESCE(s.time_created, 0), COALESCE(s.time_updated, 0),
			(SELECT COUNT(*) FROM message m WHERE m.session_id = s.id)
			FROM session s`)
		if err == nil {
			for rows.Next() {
				var h SessionHead
				if rows.Scan(&h.ID, &h.ParentID, &h.Cwd, &h.Title, &h.Created, &h.Updated, &h.MsgCount) == nil && h.ID != "" && !seen[h.ID] {
					h.Path = dbPath + "#" + h.ID
					seen[h.ID] = true
					out = append(out, h)
				}
			}
			rows.Close()
		}
	}
	return out, nil
}

func tableExists(db *sql.DB, name string) bool {
	var n int
	return db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n) == nil && n > 0
}

func listFiles(dir string) ([]SessionHead, error) {
	root := filepath.Join(dir, "storage", "session")
	matches, _ := filepath.Glob(filepath.Join(root, "*", "*.json"))
	var out []SessionHead
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var s struct {
			ID        string `json:"id"`
			ParentID  string `json:"parentID"`
			Directory string `json:"directory"`
			Title     string `json:"title"`
			Time      struct {
				Created int64 `json:"created"`
				Updated int64 `json:"updated"`
			} `json:"time"`
		}
		if json.Unmarshal(b, &s) != nil || s.ID == "" {
			continue
		}
		msgFiles, _ := filepath.Glob(filepath.Join(dir, "storage", "message", s.ID, "*.json"))
		updated := s.Time.Updated
		for _, mf := range msgFiles {
			if st, err := os.Stat(mf); err == nil && st.ModTime().UnixMilli() > updated {
				updated = st.ModTime().UnixMilli()
			}
		}
		out = append(out, SessionHead{
			ID:       s.ID,
			ParentID: s.ParentID,
			Cwd:      s.Directory,
			Title:    s.Title,
			Created:  s.Time.Created,
			Updated:  updated,
			MsgCount: int64(len(msgFiles)),
			Path:     p,
		})
	}
	return out, nil
}

// Parse reads one OpenCode session (DB path "<db>#<id>" or JSON file path)
// and returns a transcript.Result.
func Parse(path string) (transcript.Result, error) {
	res, _, err := load(path, false)
	return res, err
}

// ReadRange reads an OpenCode session as conversation turns.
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

func load(path string, view bool) (transcript.Result, []conv.Turn, error) {
	if dbPath, id, ok := Split(path); ok {
		return loadDB(dbPath, id, view)
	}
	return loadFile(path, view)
}

func loadDB(dbPath, id string, view bool) (transcript.Result, []conv.Turn, error) {
	dbGate.Lock()
	defer dbGate.Unlock()
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "opencode"
	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return res, nil, err
	}
	defer db.Close()

	// Prefer v2 if present for this session id.
	if tableExists(db, "session_v2") && tableExists(db, "session_message") {
		var cwd, title string
		var created, updated int64
		if db.QueryRow(`SELECT COALESCE(directory,''), COALESCE(title,''), COALESCE(time_created,0), COALESCE(time_updated,0) FROM session_v2 WHERE id=?`, id).
			Scan(&cwd, &title, &created, &updated) == nil {
			res.Cwd = cwd
			res.AITitle = strings.TrimSpace(title)
			res.FirstTS, res.LastTS = created, updated
			return parseV2Messages(db, id, res, view)
		}
	}
	if tableExists(db, "session") && tableExists(db, "message") {
		var cwd, title string
		var created, updated int64
		if err := db.QueryRow(`SELECT COALESCE(directory,''), COALESCE(title,''), COALESCE(time_created,0), COALESCE(time_updated,0) FROM session WHERE id=?`, id).
			Scan(&cwd, &title, &created, &updated); err != nil {
			return res, nil, err
		}
		res.Cwd = cwd
		res.AITitle = strings.TrimSpace(title)
		res.FirstTS, res.LastTS = created, updated
		return parseV1DBMessages(db, id, res, view)
	}
	return res, nil, os.ErrNotExist
}

func parseV2Messages(db *sql.DB, id string, res transcript.Result, view bool) (transcript.Result, []conv.Turn, error) {
	rows, err := db.Query(`SELECT seq, type, data FROM session_message WHERE session_id = ? ORDER BY seq`, id)
	if err != nil {
		return res, nil, err
	}
	defer rows.Close()

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	for rows.Next() {
		var seq int
		var typ string
		var raw []byte
		if err := rows.Scan(&seq, &typ, &raw); err != nil {
			continue
		}
		res.Lines++
		res.Consumed += int64(len(raw))
		var m struct {
			Text  string `json:"text"`
			Model struct {
				ID string `json:"id"`
			} `json:"model"`
			Cost   float64 `json:"cost"`
			Tokens *struct {
				Input     int64 `json:"input"`
				Output    int64 `json:"output"`
				Reasoning int64 `json:"reasoning"`
				Cache     struct {
					Read  int64 `json:"read"`
					Write int64 `json:"write"`
				} `json:"cache"`
			} `json:"tokens"`
			Time struct {
				Created   int64 `json:"created"`
				Completed int64 `json:"completed"`
			} `json:"time"`
			Content []json.RawMessage `json:"content"`
		}
		if json.Unmarshal(raw, &m) != nil {
			res.Skipped++
			continue
		}
		ts := m.Time.Completed
		if ts == 0 {
			ts = m.Time.Created
		}
		updateClock(&res, &prevTS, cur, ts)

		switch typ {
		case "user":
			text := strings.TrimSpace(m.Text)
			if text == "" {
				continue
			}
			cur++
			addPrompt(&res, &turns, cur, int64(seq), ts, text, view)
		case "assistant":
			if m.Tokens != nil {
				u := transcript.Usage{
					Input:     m.Tokens.Input,
					Output:    m.Tokens.Output + m.Tokens.Reasoning,
					CacheRead: m.Tokens.Cache.Read,
					Cache5m:   m.Tokens.Cache.Write,
				}
				if u.Input+u.Output+u.CacheRead+u.Cache5m > 0 {
					resp := transcript.Response{
						Key:   fmt.Sprintf("opencode:%s:%d", id, seq),
						TS:    ts,
						Model: m.Model.ID,
						Usage: u,
						Turn:  cur,
					}
					if m.Cost > 0 {
						resp.Cost, resp.HasCost = m.Cost, true
					}
					res.Responses = append(res.Responses, resp)
				}
			}
			t := ensureTurn(&turns, cur, int64(seq))
			for _, partRaw := range m.Content {
				handlePart(&res, t, "assistant", m.Model.ID, ts, cur, partRaw, view)
			}
		}
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, rows.Err()
}

type v1Msg struct {
	ID      string  `json:"id"`
	Role    string  `json:"role"`
	ModelID string  `json:"modelID"`
	Model   struct {
		ID string `json:"id"`
	} `json:"model"`
	Cost float64 `json:"cost"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
	Tokens *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
	Semantics *struct {
		Origin string `json:"origin"`
	} `json:"semantics"`
	Metadata *struct {
		ForkOrigin *struct {
			MessageID string `json:"messageId"`
		} `json:"forkOrigin"`
	} `json:"metadata"`
}

func parseV1DBMessages(db *sql.DB, id string, res transcript.Result, view bool) (transcript.Result, []conv.Turn, error) {
	rows, err := db.Query(`SELECT id, data FROM message WHERE session_id = ?`, id)
	if err != nil {
		return res, nil, err
	}
	var msgs []v1Msg
	for rows.Next() {
		var mid string
		var raw []byte
		if err := rows.Scan(&mid, &raw); err != nil {
			continue
		}
		res.Lines++
		res.Consumed += int64(len(raw))
		var m v1Msg
		if json.Unmarshal(raw, &m) == nil {
			if m.ID == "" {
				m.ID = mid
			}
			msgs = append(msgs, m)
		}
	}
	rows.Close()
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].Time.Created != msgs[j].Time.Created {
			return msgs[i].Time.Created < msgs[j].Time.Created
		}
		return msgs[i].ID < msgs[j].ID
	})

	// Load parts grouped by message_id.
	partsByMsg := map[string][][]byte{}
	if tableExists(db, "part") {
		prows, err := db.Query(`SELECT message_id, data FROM part WHERE session_id = ? ORDER BY id`, id)
		if err == nil {
			for prows.Next() {
				var mid string
				var raw []byte
				if prows.Scan(&mid, &raw) == nil {
					cp := append([]byte(nil), raw...)
					partsByMsg[mid] = append(partsByMsg[mid], cp)
				}
			}
			prows.Close()
		}
	}
	return buildV1(id, msgs, partsByMsg, res, view)
}

func loadFile(path string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "opencode"
	b, err := os.ReadFile(path)
	if err != nil {
		return res, nil, err
	}
	res.Consumed = int64(len(b))
	var s struct {
		ID        string `json:"id"`
		Directory string `json:"directory"`
		Title     string `json:"title"`
		Time      struct {
			Created int64 `json:"created"`
			Updated int64 `json:"updated"`
		} `json:"time"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return res, nil, err
	}
	res.Cwd = s.Directory
	res.AITitle = strings.TrimSpace(s.Title)
	res.FirstTS, res.LastTS = s.Time.Created, s.Time.Updated

	storageDir := filepath.Dir(filepath.Dir(filepath.Dir(path))) // .../storage
	msgFiles, _ := filepath.Glob(filepath.Join(storageDir, "message", s.ID, "*.json"))
	var msgs []v1Msg
	for _, mf := range msgFiles {
		mb, err := os.ReadFile(mf)
		if err != nil {
			continue
		}
		res.Lines++
		res.Consumed += int64(len(mb))
		var m v1Msg
		if json.Unmarshal(mb, &m) == nil {
			if m.ID == "" {
				m.ID = strings.TrimSuffix(filepath.Base(mf), ".json")
			}
			msgs = append(msgs, m)
		}
	}
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].Time.Created != msgs[j].Time.Created {
			return msgs[i].Time.Created < msgs[j].Time.Created
		}
		return msgs[i].ID < msgs[j].ID
	})
	partsByMsg := map[string][][]byte{}
	for _, m := range msgs {
		pfs, _ := filepath.Glob(filepath.Join(storageDir, "part", m.ID, "*.json"))
		sort.Strings(pfs)
		for _, pf := range pfs {
			if pb, err := os.ReadFile(pf); err == nil {
				partsByMsg[m.ID] = append(partsByMsg[m.ID], pb)
			}
		}
	}
	return buildV1(s.ID, msgs, partsByMsg, res, view)
}

func buildV1(id string, msgs []v1Msg, partsByMsg map[string][][]byte, res transcript.Result, view bool) (transcript.Result, []conv.Turn, error) {
	var turns []conv.Turn
	cur := 0
	var prevTS int64
	for idx, m := range msgs {
		ts := m.Time.Completed
		if ts == 0 {
			ts = m.Time.Created
		}
		updateClock(&res, &prevTS, cur, ts)
		parts := partsByMsg[m.ID]
		switch m.Role {
		case "user":
			// ZCode marks agent-injected user rows with semantics.origin != "real_user".
			if m.Semantics != nil && m.Semantics.Origin != "" && m.Semantics.Origin != "real_user" {
				continue
			}
			var tb strings.Builder
			for _, p := range parts {
				var pp struct {
					Type      string `json:"type"`
					Text      string `json:"text"`
					Synthetic bool   `json:"synthetic"`
					Ignored   bool   `json:"ignored"`
				}
				if json.Unmarshal(p, &pp) == nil && !pp.Synthetic && !pp.Ignored && pp.Type == "text" && strings.TrimSpace(pp.Text) != "" {
					if tb.Len() > 0 {
						tb.WriteByte('\n')
					}
					tb.WriteString(pp.Text)
				}
			}
			if text := strings.TrimSpace(tb.String()); text != "" {
				cur++
				addPrompt(&res, &turns, cur, int64(idx), ts, text, view)
			}
		case "assistant":
			modelID := m.ModelID
			if modelID == "" {
				modelID = m.Model.ID
			}
			isCopied := m.Metadata != nil && m.Metadata.ForkOrigin != nil && m.Metadata.ForkOrigin.MessageID != "" && m.Metadata.ForkOrigin.MessageID != m.ID
			if m.Tokens != nil && !isCopied {
				u := transcript.Usage{
					Input:     m.Tokens.Input,
					Output:    m.Tokens.Output + m.Tokens.Reasoning,
					CacheRead: m.Tokens.Cache.Read,
					Cache5m:   m.Tokens.Cache.Write,
				}
				if u.Input+u.Output+u.CacheRead+u.Cache5m > 0 {
					resp := transcript.Response{
						Key:   fmt.Sprintf("opencode:%s:%s", id, m.ID),
						TS:    ts,
						Model: modelID,
						Usage: u,
						Turn:  cur,
					}
					if m.Cost > 0 {
						resp.Cost, resp.HasCost = m.Cost, true
					}
					res.Responses = append(res.Responses, resp)
				}
			}
			t := ensureTurn(&turns, cur, int64(idx))
			for _, partRaw := range parts {
				handlePart(&res, t, "assistant", modelID, ts, cur, partRaw, view)
			}
		}
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

func handlePart(res *transcript.Result, t *conv.Turn, role, model string, ts int64, cur int, raw []byte, view bool) {
	var p struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Name      string `json:"name"`
		Tool      string `json:"tool"`
		CallID    string `json:"callID"`
		Synthetic bool   `json:"synthetic"`
		Ignored   bool   `json:"ignored"`
		State     struct {
			Status  string          `json:"status"`
			Input   json.RawMessage `json:"input"`
			Output  string          `json:"output"`
			Error   string          `json:"error"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"state"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Synthetic || p.Ignored {
		return
	}
	switch p.Type {
	case "text":
		if view && strings.TrimSpace(p.Text) != "" {
			t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Model: model, Text: p.Text})
		}
	case "reasoning":
		if view && strings.TrimSpace(p.Text) != "" {
			t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Model: model, Text: p.Text})
		}
	case "tool":
		name := p.Name
		if name == "" {
			name = p.Tool
		}
		if name == "" {
			name = "tool"
		}
		res.ToolCalls++
		res.Tools[name]++
		if cur > 0 {
			turnStat(res, cur).ToolCalls++
		}
		if view {
			out := p.State.Output
			if out == "" && p.State.Error != "" {
				out = p.State.Error
			}
			if out == "" {
				var sb strings.Builder
				for _, r := range p.State.Content {
					if r.Type == "text" && r.Text != "" {
						if sb.Len() > 0 {
							sb.WriteByte('\n')
						}
						sb.WriteString(r.Text)
					}
				}
				out = sb.String()
			}
			c := &conv.Call{
				ID:        p.CallID,
				Name:      name,
				Input:     p.State.Input,
				Summary:   summarizeTool(name, p.State.Input),
				Output:    clipOutput(out),
				OutputLen: len(out),
				Done:      out != "" || p.State.Status == "completed" || p.State.Status == "error",
				IsError:   p.State.Status == "error" || p.State.Error != "",
			}
			t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindTool, At: msTime(ts), Model: model, Call: c})
		}
	}
}

func addPrompt(res *transcript.Result, turns *[]conv.Turn, seq int, off, ts int64, text string, view bool) {
	keep := text
	if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
		keep = string([]rune(keep)[:transcript.MaxPromptText])
	}
	res.Turns = append(res.Turns, transcript.Turn{
		Seq:    seq,
		Offset: off,
		TS:     ts,
		Kind:   transcript.PromptHuman,
		Text:   keep,
		Chars:  utf8.RuneCountInString(text),
	})
	res.TypedPrompts++
	if res.FirstPrompt == "" {
		res.FirstPrompt = text
	}
	if name, ok := transcript.CommandName(text); ok {
		res.Commands[name]++
	}
	if view {
		*turns = append(*turns, conv.Turn{
			Seq:     seq,
			Offset:  off,
			Speaker: Speaker,
			Entries: []conv.Entry{{Kind: conv.KindPrompt, At: msTime(ts), Text: text, Label: transcript.PromptHuman}},
		})
	}
}

func updateClock(res *transcript.Result, prevTS *int64, cur int, ts int64) {
	if ts <= 0 {
		return
	}
	if res.FirstTS == 0 || ts < res.FirstTS {
		res.FirstTS = ts
	}
	if ts > res.LastTS {
		res.LastTS = ts
	}
	if *prevTS > 0 && ts > *prevTS {
		gap := ts - *prevTS
		if gap < int64(transcript.ActiveGap/time.Millisecond) {
			res.ActiveMS += gap
			res.Activity[ts/3_600_000] += gap
			if cur > 0 {
				turnStat(res, cur).ActiveMS += gap
			}
		}
	}
	if cur > 0 {
		st := turnStat(res, cur)
		if ts > st.LastTS {
			st.LastTS = ts
		}
	}
	*prevTS = ts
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
		for _, k := range []string{"command", "filePath", "file_path", "path", "pattern", "query", "url"} {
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
