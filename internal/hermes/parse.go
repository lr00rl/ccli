// Package hermes reads Hermes Agent (Nous Research) sessions from
// ~/.hermes/state.db (or named profiles under ~/.hermes/profiles/<name>/state.db).
// All SQLite access uses sqlitero so no -wal/-shm sidecar is ever created.
package hermes

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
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

// Speaker names the model's side of a Hermes Agent conversation.
const Speaker = "Hermes"

const jsonContentPrefix = "\x00json:"

// SessionHead is one session row in Hermes's state.db.
type SessionHead struct {
	ID       string
	Cwd      string
	Title    string
	Started  int64
	Last     int64
	MsgCount int64
	HeadHash string
	Path     string // "<state.db>#<url-escaped-id>"
}

var dbGate sync.Mutex

// Split separates "<state.db>#<url-escaped-id>".
func Split(path string) (dbPath, id string, ok bool) {
	i := strings.LastIndex(path, "#")
	if i <= 0 || i == len(path)-1 {
		return "", "", false
	}
	sid, err := url.QueryUnescape(path[i+1:])
	if err != nil || sid == "" {
		return "", "", false
	}
	return path[:i], sid, true
}

// List reads all sessions in <dir>/state.db.
func List(dir string) ([]SessionHead, error) {
	dbPath := filepath.Join(dir, "state.db")
	if st, err := os.Stat(dbPath); err != nil || !st.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	dbGate.Lock()
	defer dbGate.Unlock()
	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	scols := tableCols(db, "sessions")
	if !scols["id"] {
		return nil, nil
	}
	mcols := tableCols(db, "messages")
	ucols := tableCols(db, "session_model_usage")

	msgCountExpr, msgLastExpr, joins := "0", "0", ""
	if mcols["session_id"] {
		msgCountExpr = "COALESCE(m.cnt, 0)"
		if mcols["timestamp"] {
			msgLastExpr = "COALESCE(m.last_ts, 0)"
			joins += " LEFT JOIN (SELECT session_id, COUNT(*) AS cnt, MAX(timestamp) AS last_ts FROM messages GROUP BY session_id) m ON m.session_id = sessions.id"
		} else {
			joins += " LEFT JOIN (SELECT session_id, COUNT(*) AS cnt FROM messages GROUP BY session_id) m ON m.session_id = sessions.id"
		}
	}
	usageLastExpr := "0"
	if ucols["session_id"] && ucols["last_seen"] {
		usageLastExpr = "COALESCE(u.last_seen, 0)"
		joins += " LEFT JOIN (SELECT session_id, MAX(last_seen) AS last_seen FROM session_model_usage GROUP BY session_id) u ON u.session_id = sessions.id"
	}

	q := "SELECT sessions.id, " +
		selCols(scols, []string{"cwd", "title"}, "''") + ", " +
		selCols(scols, []string{"started_at", "ended_at", "last_activity_at", "input_tokens", "output_tokens"}, "0") + ", " +
		msgCountExpr + ", " + msgLastExpr + ", " + usageLastExpr +
		" FROM sessions" + joins

	rows, err := db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := map[string]SessionHead{}
	for rows.Next() {
		var id, cwd, title string
		var startS, endS, lastS, msgLastS, usageLastS float64
		var inTok, outTok, msgCnt int64
		if rows.Scan(&id, &cwd, &title, &startS, &endS, &lastS, &inTok, &outTok, &msgCnt, &msgLastS, &usageLastS) != nil || id == "" {
			continue
		}
		last := maxFloat(startS, endS, lastS, msgLastS, usageLastS)
		h := SessionHead{
			ID:       id,
			Cwd:      cwd,
			Title:    strings.TrimSpace(title),
			Started:  secToMS(startS),
			Last:     secToMS(last),
			MsgCount: msgCnt,
			HeadHash: fmt.Sprintf("%d:%d:%d:%d", msgCnt, inTok, outTok, secToMS(last)),
			Path:     dbPath + "#" + url.QueryEscape(id),
		}
		if prev, ok := byID[id]; !ok || h.Last > prev.Last {
			byID[id] = h
		}
	}
	out := make([]SessionHead, 0, len(byID))
	for _, h := range byID {
		out = append(out, h)
	}
	return out, rows.Err()
}

// Parse reads one Hermes session from state.db and returns a transcript.Result.
func Parse(path string) (transcript.Result, error) {
	res, _, err := load(path, false)
	return res, err
}

// ReadRange reads one Hermes session as conversation turns.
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
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "hermes"
	dbPath, sid, ok := Split(path)
	if !ok {
		return res, nil, os.ErrNotExist
	}
	dbGate.Lock()
	defer dbGate.Unlock()
	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return res, nil, err
	}
	defer db.Close()

	scols := tableCols(db, "sessions")
	mcols := tableCols(db, "messages")
	ucols := tableCols(db, "session_model_usage")

	var title, cwd, sessModel string
	var startS, endS, lastS float64
	var sessIn, sessOut, sessCR, sessCW int64
	sq := "SELECT " +
		selCols(scols, []string{"title", "cwd", "model"}, "''") + ", " +
		selCols(scols, []string{"started_at", "ended_at", "last_activity_at"}, "0") + ", " +
		selCols(scols, []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"}, "0") +
		" FROM sessions WHERE id = ? LIMIT 1"
	if err := db.QueryRow(sq, sid).Scan(&title, &cwd, &sessModel, &startS, &endS, &lastS, &sessIn, &sessOut, &sessCR, &sessCW); err != nil {
		return res, nil, err
	}
	res.Cwd = cwd
	res.AITitle = strings.TrimSpace(title)
	res.FirstTS = secToMS(startS)
	res.LastTS = secToMS(maxFloat(startS, endS, lastS))

	// Read messages if table exists.
	var turns []conv.Turn
	cur := 0
	var prevTS int64
	callByID := map[string]*conv.Call{}

	if mcols["session_id"] && mcols["role"] {
		orderCol := "rowid"
		if mcols["id"] {
			orderCol = "id"
		}
		where := "session_id = ?"
		if mcols["active"] {
			where += " AND COALESCE(active, 1) != 0"
		}
		mq := "SELECT " +
			selCols(mcols, []string{"role", "content", "reasoning", "tool_calls", "tool_call_id", "tool_name", "display_kind"}, "''") + ", " +
			selCols(mcols, []string{"timestamp"}, "0") +
			" FROM messages WHERE " + where + " ORDER BY " + orderCol
		rows, err := db.Query(mq, sid)
		if err == nil {
			idx := 0
			for rows.Next() {
				var role, content, reasoning, toolCalls, toolCallID, toolName, displayKind string
				var tsS float64
				if rows.Scan(&role, &content, &reasoning, &toolCalls, &toolCallID, &toolName, &displayKind, &tsS) != nil {
					continue
				}
				idx++
				res.Lines++
				res.Consumed += int64(len(content) + len(reasoning) + len(toolCalls))
				if displayKind == "hidden" {
					continue
				}
				ts := secToMS(tsS)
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

				switch role {
				case "user":
					text, imgs := decodeHermesContent(content)
					trimmed := strings.TrimSpace(text)
					if trimmed == "" && imgs == 0 {
						continue
					}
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
						Images: imgs,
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
							Entries: []conv.Entry{{
								Kind:   conv.KindPrompt,
								At:     msTime(ts),
								Text:   trimmed,
								Label:  transcript.PromptHuman,
								Images: imgs,
							}},
						})
					}

				case "assistant":
					t := ensureTurn(&turns, cur, int64(idx))
					if view && strings.TrimSpace(reasoning) != "" {
						t.Entries = append(t.Entries, conv.Entry{
							Kind:  conv.KindThinking,
							At:    msTime(ts),
							Model: sessModel,
							Text:  reasoning,
						})
					}
					if view {
						text, _ := decodeHermesContent(content)
						if strings.TrimSpace(text) != "" {
							t.Entries = append(t.Entries, conv.Entry{
								Kind:  conv.KindText,
								At:    msTime(ts),
								Model: sessModel,
								Text:  text,
							})
						}
					}
					if toolCalls != "" {
						var tcs []struct {
							ID       string `json:"id"`
							Function struct {
								Name      string          `json:"name"`
								Arguments json.RawMessage `json:"arguments"`
							} `json:"function"`
						}
						if json.Unmarshal([]byte(toolCalls), &tcs) == nil {
							for _, tc := range tcs {
								name := tc.Function.Name
								if name == "" {
									continue
								}
								rawArgs := tc.Function.Arguments
								var s string
								if json.Unmarshal(rawArgs, &s) == nil && json.Valid([]byte(s)) {
									rawArgs = json.RawMessage(s)
								}
								c := &conv.Call{
									ID:      tc.ID,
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
									t.Entries = append(t.Entries, conv.Entry{
										Kind:  conv.KindTool,
										At:    msTime(ts),
										Model: sessModel,
										Call:  c,
									})
								}
							}
						}
					}

				case "tool":
					if view {
						out, _ := decodeHermesContent(content)
						if c, ok := callByID[toolCallID]; ok {
							c.Done = true
							c.OutputLen = len(out)
							c.Output = clipOutput(out)
						}
					}
				}
			}
			rows.Close()
		}
	}

	// Read token usage from session_model_usage (preferred) or sessions fallback.
	hasUsage := false
	if ucols["session_id"] && ucols["model"] {
		uq := "SELECT " +
			selCols(ucols, []string{"model", "task"}, "''") + ", " +
			selCols(ucols, []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"}, "0") + ", " +
			selCols(ucols, []string{"last_seen"}, "0") +
			" FROM session_model_usage WHERE session_id = ?"
		if rows, err := db.Query(uq, sid); err == nil {
			i := 0
			var mainIn, mainOut, mainCR, mainCW int64
			for rows.Next() {
				var model, task string
				var in, out, cr, cw int64
				var seenS float64
				if rows.Scan(&model, &task, &in, &out, &cr, &cw, &seenS) != nil {
					continue
				}
				if in+out+cr+cw == 0 {
					continue
				}
				i++
				hasUsage = true
				if task == "" {
					mainIn += in
					mainOut += out
					mainCR += cr
					mainCW += cw
				}
				ts := secToMS(seenS)
				if ts == 0 {
					ts = res.LastTS
				}
				res.Responses = append(res.Responses, transcript.Response{
					Key:   fmt.Sprintf("hermes:%s:%s:%s:%d", sid, model, task, i),
					TS:    ts,
					Model: model,
					Usage: transcript.Usage{Input: in, Output: out, CacheRead: cr, Cache5m: cw},
					Turn:  max(1, cur),
				})
			}
			rows.Close()
			// Reconcile any unattributed main-loop residual in sessions table.
			resIn := max(int64(0), sessIn-mainIn)
			resOut := max(int64(0), sessOut-mainOut)
			resCR := max(int64(0), sessCR-mainCR)
			resCW := max(int64(0), sessCW-mainCW)
			if resIn+resOut+resCR+resCW > 0 {
				res.Responses = append(res.Responses, transcript.Response{
					Key:   fmt.Sprintf("hermes:%s:residual", sid),
					TS:    res.LastTS,
					Model: sessModel,
					Usage: transcript.Usage{Input: resIn, Output: resOut, CacheRead: resCR, Cache5m: resCW},
					Turn:  max(1, cur),
				})
			}
		}
	}
	if !hasUsage && sessIn+sessOut+sessCR+sessCW > 0 {
		res.Responses = append(res.Responses, transcript.Response{
			Key:   fmt.Sprintf("hermes:%s:session", sid),
			TS:    res.LastTS,
			Model: sessModel,
			Usage: transcript.Usage{Input: sessIn, Output: sessOut, CacheRead: sessCR, Cache5m: sessCW},
			Turn:  max(1, cur),
		})
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

func decodeHermesContent(raw string) (text string, images int) {
	encoded, ok := strings.CutPrefix(raw, jsonContentPrefix)
	if !ok {
		return raw, 0
	}
	var parts []json.RawMessage
	if json.Unmarshal([]byte(encoded), &parts) != nil {
		return encoded, 0
	}
	var sb strings.Builder
	for _, p := range parts {
		var s string
		if json.Unmarshal(p, &s) == nil {
			if s != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(s)
			}
			continue
		}
		var obj struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(p, &obj) != nil {
			continue
		}
		switch obj.Type {
		case "text", "input_text", "output_text", "":
			if obj.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(obj.Text)
			}
		case "image", "image_url", "input_image":
			images++
		}
	}
	return sb.String(), images
}

func tableCols(db *sql.DB, table string) map[string]bool {
	cols := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return cols
	}
	defer rows.Close()
	for rows.Next() {
		var cid, req, pk int
		var name, kind string
		var def any
		if rows.Scan(&cid, &name, &kind, &req, &def, &pk) == nil {
			cols[name] = true
		}
	}
	return cols
}

func selCols(cols map[string]bool, names []string, fallback string) string {
	parts := make([]string, len(names))
	for i, n := range names {
		if cols[n] {
			parts[i] = "COALESCE(" + n + ", " + fallback + ")"
		} else {
			parts[i] = fallback
		}
	}
	return strings.Join(parts, ", ")
}

func secToMS(sec float64) int64 {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0
	}
	if sec > 1e12 {
		return int64(sec)
	}
	return int64(sec * 1000)
}

func maxFloat(vs ...float64) float64 {
	var m float64
	for _, v := range vs {
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v > m {
			m = v
		}
	}
	return m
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
