// Package dsh reads DeepSeek Harness (dsh) sessions under ~/.dsh/sessions/.
// Supports plain JSONL (session.jsonl, session.v<N>.jsonl). When compressed
// .zstd files exist alongside uncompressed files, uncompressed files are read;
// zstd decompression is intentionally avoided so ccli keeps its minimal pure-Go
// dependency tree.
package dsh

import (
	"bufio"
	"bytes"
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

// Speaker names the model's side of a DeepSeek Harness conversation.
const Speaker = "DSH"

// Header is line 0 of a dsh session.jsonl file.
type Header struct {
	Type            string `json:"type"`
	Version         int    `json:"version"`
	ID              string `json:"id"`
	Cwd             string `json:"cwd"`
	CreatedAt       int64  `json:"createdAt"`
	ParentSession   string `json:"parentSession"`
	DelegationDepth int    `json:"delegationDepth"`
	SeedLength      int64  `json:"seedLength"`
	IsSeeded        bool   `json:"isSeeded"`
}

var reFileName = regexp.MustCompile(`^session(?:\.v(\d+))?\.jsonl$`)

// PickLatestFile returns the highest-version plain JSONL session file in dir.
func PickLatestFile(dir string) (string, bool) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	var best string
	bestVer := -1
	var bestMod time.Time
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		m := reFileName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		ver, _ := strconv.Atoi(m[1])
		info, err := e.Info()
		if err != nil {
			continue
		}
		if ver > bestVer || (ver == bestVer && info.ModTime().After(bestMod)) {
			best = filepath.Join(dir, e.Name())
			bestVer = ver
			bestMod = info.ModTime()
		}
	}
	return best, best != ""
}

// ReadHeader reads line 0 of a dsh session JSONL file.
func ReadHeader(path string) (Header, bool) {
	f, err := os.Open(path)
	if err != nil {
		return Header{}, false
	}
	defer f.Close()
	line, _ := bufio.NewReader(f).ReadBytes('\n')
	var h Header
	if json.Unmarshal(bytes.TrimSpace(line), &h) != nil || h.Type != "session" || h.ID == "" {
		return Header{}, false
	}
	return h, true
}

// Parse reads a dsh session.jsonl file and returns a transcript.Result.
func Parse(path string) (transcript.Result, error) {
	res, _, err := load(path, false)
	return res, err
}

// ReadRange reads a dsh session.jsonl file as conversation turns.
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

type eventLine struct {
	Type string `json:"type"`
	Seq  *int64 `json:"seq"`
	Time int64  `json:"time"`
	Data struct {
		Content json.RawMessage `json:"content"`
		Source  struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"source"`
		ID        string          `json:"id"`
		CallID    string          `json:"callId"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Output    json.RawMessage `json:"output"`
		Title     string          `json:"title"`
		Inherited bool            `json:"inherited"`
		Message   struct {
			Content   json.RawMessage `json:"content"`
			Reasoning string          `json:"reasoning"`
			Source    struct {
				Model string `json:"model"`
			} `json:"source"`
		} `json:"message"`
		Usage *struct {
			Input      int64 `json:"inputTokens"`
			Output     int64 `json:"outputTokens"`
			CacheRead  int64 `json:"cacheReadTokens"`
			CacheWrite int64 `json:"cacheWriteTokens"`
		} `json:"usage"`
	} `json:"data"`
}

func load(path string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "dsh"

	f, err := os.Open(path)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	var head Header
	var turns []conv.Turn
	cur := 0
	var prevTS int64
	callByID := map[string]*conv.Call{}
	respSeq := 0

	br := bufio.NewReaderSize(f, 128<<10)
	var off int64
	first := true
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
		if first {
			first = false
			if json.Unmarshal(trimmed, &head) == nil && head.Type == "session" {
				res.Cwd = head.Cwd
				if head.CreatedAt > 0 {
					res.FirstTS = head.CreatedAt
				}
				if err == io.EOF {
					break
				}
				continue
			}
		}
		res.Lines++
		var e eventLine
		if json.Unmarshal(trimmed, &e) != nil || e.Type == "" {
			res.Skipped++
			if err == io.EOF {
				break
			}
			continue
		}
		// Skip inherited fork seed when indexing.
		if !view {
			if e.Type == "session/end-seed" && head.Version >= 2 && head.IsSeeded && e.Data.Inherited {
				// Reset usage accumulated from inherited seed events.
				res.Responses = nil
				res.ToolCalls = 0
				res.Tools = map[string]int{}
				res.ActiveMS = 0
				res.Activity = map[int64]int64{}
				if err == io.EOF {
					break
				}
				continue
			}
			if head.Version < 2 && e.Seq != nil && *e.Seq < head.SeedLength {
				if err == io.EOF {
					break
				}
				continue
			}
		}

		ts := e.Time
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

		switch e.Type {
		case "session/title":
			if t := strings.TrimSpace(e.Data.Title); t != "" {
				res.AITitle = t
			}
		case "user/message":
			if e.Data.Source.Kind == "skill-invocation" && e.Data.Source.Name != "" {
				res.Skills[e.Data.Source.Name]++
				continue
			}
			if e.Data.Source.Kind != "" && e.Data.Source.Kind != "user" {
				continue
			}
			text := strings.TrimSpace(decodeContent(e.Data.Content))
			if text == "" {
				continue
			}
			cur++
			keep := text
			if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
				keep = string([]rune(keep)[:transcript.MaxPromptText])
			}
			res.Turns = append(res.Turns, transcript.Turn{
				Seq:    cur,
				Offset: start,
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
				turns = append(turns, conv.Turn{
					Seq:     cur,
					Offset:  start,
					Speaker: Speaker,
					Entries: []conv.Entry{{Kind: conv.KindPrompt, At: msTime(ts), Text: text, Label: transcript.PromptHuman}},
				})
			}

		case "assistant/message":
			model := e.Data.Message.Source.Model
			if u := e.Data.Usage; u != nil && u.Input+u.Output+u.CacheRead+u.CacheWrite > 0 {
				respSeq++
				res.Responses = append(res.Responses, transcript.Response{
					Key:   fmt.Sprintf("dsh:%s:%d", head.ID, respSeq),
					TS:    ts,
					Model: model,
					Usage: transcript.Usage{
						Input:     u.Input,
						Output:    u.Output,
						CacheRead: u.CacheRead,
						Cache5m:   u.CacheWrite,
					},
					Turn: cur,
				})
			}
			if view {
				t := ensureTurn(&turns, cur, start)
				if strings.TrimSpace(e.Data.Message.Reasoning) != "" {
					t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Model: model, Text: e.Data.Message.Reasoning})
				}
				txt := strings.TrimSpace(decodeContent(e.Data.Message.Content))
				if txt == "" {
					txt = strings.TrimSpace(decodeContent(e.Data.Content))
				}
				if txt != "" {
					t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Model: model, Text: txt})
				}
			}

		case "tool/call":
			rawArgs := json.RawMessage(e.Data.Arguments)
			if !json.Valid(rawArgs) {
				rawArgs, _ = json.Marshal(e.Data.Arguments)
			}
			id := e.Data.CallID
			if id == "" {
				id = e.Data.ID
			}
			c := &conv.Call{
				ID:      id,
				Name:    e.Data.Name,
				Input:   rawArgs,
				Summary: summarizeTool(e.Data.Name, rawArgs),
			}
			if id != "" {
				callByID[id] = c
			}
			res.ToolCalls++
			res.Tools[e.Data.Name]++
			if e.Data.Name == "skill" {
				var sk struct {
					Name string `json:"name"`
				}
				if json.Unmarshal(rawArgs, &sk) == nil && sk.Name != "" {
					res.Skills[sk.Name]++
				}
			}
			if cur > 0 {
				turnStat(&res, cur).ToolCalls++
			}
			if view {
				ensureTurn(&turns, cur, start).Entries = append(ensureTurn(&turns, cur, start).Entries, conv.Entry{
					Kind: conv.KindTool, At: msTime(ts), Call: c,
				})
			}

		case "tool/result":
			if view {
				id := e.Data.CallID
				if id == "" {
					id = e.Data.ID
				}
				if c, ok := callByID[id]; ok {
					out := decodeContent(e.Data.Output)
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

func decodeContent(raw json.RawMessage) string {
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
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var sb strings.Builder
		for _, b := range blocks {
			if (b.Type == "" || b.Type == "text" || b.Type == "input_text" || b.Type == "output_text") && b.Text != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(b.Text)
			}
		}
		return sb.String()
	}
	return ""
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
