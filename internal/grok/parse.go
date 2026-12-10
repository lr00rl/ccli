// Package grok reads Grok Build sessions. It supports both storage layouts:
//
//  1. agent-host layout: ~/.grok/agent-host/sessions/<id>/ holding
//     session.sqlite (ItemTable + cursorDiskKV content-addressed blobs),
//     meta.json, usage.json, grok-session-model, grok-last-active-at, plus
//     subagent linkage in ~/.grok/agent-host/data.sqlite and
//     ~/.grok/agent-host/projects/*/agent-transcripts/<parent>/subagents/.
//  2. legacy updates layout: ~/.grok/sessions/<url-encoded-cwd>/<id>/ holding
//     updates.jsonl and summary.json (and optional subagents/).
//
// The package only ever reads, opening SQLite files via sqlitero so no -shm
// or -wal sidecar is ever created.
package grok

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lr00rl/ccli/internal/conv"
	"github.com/lr00rl/ccli/internal/sqlitero"
	"github.com/lr00rl/ccli/internal/transcript"
)

// Speaker names the model's side of a Grok Build conversation.
const Speaker = "Grok"

// Layout distinguishes the two Grok Build session storage formats.
const (
	LayoutAgentHost = "agent-host"
	LayoutUpdates   = "updates"
)

// SessionMeta holds discovered metadata for a Grok Build session.
type SessionMeta struct {
	ID            string
	Layout        string
	Path          string // session.sqlite (agent-host) or updates.jsonl (updates)
	Dir           string // session directory
	Cwd           string
	Title         string
	Model         string
	CreatedMS     int64
	UpdatedMS     int64
	IsSubagent    bool
	ParentSession string
	ToolUseID     string
	AgentType     string
	Stamp         int64 // newest mtime across sidecar files (Unix ms)
	Size          int64 // aggregate size for change detection
}

// SubagentLink links a child agent-host session to its parent session and tool call.
type SubagentLink struct {
	RootSession   string
	ParentSession string
	ToolCallID    string
	ChildSession  string
}

// ReadDaemonLinks reads subagent invocation links from
// <grokDir>/agent-host/data.sqlite without creating sidecar files.
func ReadDaemonLinks(grokDir string) map[string]SubagentLink {
	out := map[string]SubagentLink{}
	dbPath := filepath.Join(grokDir, "agent-host", "data.sqlite")
	if _, err := os.Stat(dbPath); err != nil {
		return out
	}
	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return out
	}
	defer db.Close()
	rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key LIKE 'agentHostDaemon:subagentInvocation:%'`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var val []byte
		if err := rows.Scan(&key, &val); err != nil {
			continue
		}
		link := parseSubagentInvocationProto(val)
		if link.ChildSession == "" {
			continue
		}
		// Fallback to key segments if protobuf fields are incomplete:
		// agentHostDaemon:subagentInvocation:<root>:<parent>:<toolCallId>
		if link.RootSession == "" || link.ParentSession == "" || link.ToolCallID == "" {
			rest := strings.TrimPrefix(key, "agentHostDaemon:subagentInvocation:")
			if parts := strings.SplitN(rest, ":", 3); len(parts) == 3 {
				if link.RootSession == "" {
					link.RootSession = parts[0]
				}
				if link.ParentSession == "" {
					link.ParentSession = parts[1]
				}
				if link.ToolCallID == "" {
					link.ToolCallID = parts[2]
				}
			}
		}
		out[link.ChildSession] = link
	}
	return out
}

// parseSubagentInvocationProto extracts fields 1..4 from the protobuf payload
// stored under agentHostDaemon:subagentInvocation:*:
//
//	field 1: rootSessionId (string)
//	field 2: parentSessionId (string)
//	field 3: toolCallId (string)
//	field 4: childSessionId (string)
func parseSubagentInvocationProto(b []byte) SubagentLink {
	var link SubagentLink
	i := 0
	for i < len(b) {
		tag, n := readVarint(b[i:])
		if n <= 0 {
			break
		}
		i += n
		field, wire := tag>>3, tag&7
		switch wire {
		case 0:
			_, vn := readVarint(b[i:])
			if vn <= 0 {
				return link
			}
			i += vn
		case 2:
			ln, lnN := readVarint(b[i:])
			if lnN <= 0 || i+lnN+int(ln) > len(b) {
				return link
			}
			i += lnN
			val := string(b[i : i+int(ln)])
			i += int(ln)
			switch field {
			case 1:
				link.RootSession = val
			case 2:
				link.ParentSession = val
			case 3:
				link.ToolCallID = val
			case 4:
				link.ChildSession = val
			}
		case 1:
			if i+8 > len(b) {
				return link
			}
			i += 8
		case 5:
			if i+4 > len(b) {
				return link
			}
			i += 4
		default:
			return link
		}
	}
	return link
}

// ProjectSubagentParents scans
// <grokDir>/agent-host/projects/*/agent-transcripts/<parent>/subagents/<child>.jsonl
// as a secondary source of child -> parent relationships when data.sqlite is absent.
func ProjectSubagentParents(grokDir string) map[string]string {
	out := map[string]string{}
	matches, _ := filepath.Glob(filepath.Join(grokDir, "agent-host", "projects", "*", "agent-transcripts", "*", "subagents", "*.jsonl"))
	for _, m := range matches {
		child := strings.TrimSuffix(filepath.Base(m), ".jsonl")
		parent := filepath.Base(filepath.Dir(filepath.Dir(m)))
		if child != "" && parent != "" && child != parent {
			out[child] = parent
		}
	}
	return out
}

// ReadAgentHostMeta reads meta.json and lightweight sidecars for one
// agent-host session directory (<grokDir>/agent-host/sessions/<id>).
func ReadAgentHostMeta(dir string) (SessionMeta, bool) {
	dbPath := filepath.Join(dir, "session.sqlite")
	st, err := os.Stat(dbPath)
	if err != nil || !st.Mode().IsRegular() {
		return SessionMeta{}, false
	}
	id := filepath.Base(dir)
	sm := SessionMeta{
		ID:     id,
		Layout: LayoutAgentHost,
		Path:   dbPath,
		Dir:    dir,
		Size:   st.Size(),
		Stamp:  st.ModTime().UnixMilli(),
	}
	metaPath := filepath.Join(dir, "meta.json")
	if b, err := os.ReadFile(metaPath); err == nil {
		var m struct {
			SessionID      string   `json:"sessionId"`
			Title          string   `json:"title"`
			CreatedAtMs    int64    `json:"createdAtMs"`
			UpdatedAtMs    int64    `json:"updatedAtMs"`
			WorkspacePaths []string `json:"workspacePaths"`
		}
		if json.Unmarshal(b, &m) == nil {
			if m.SessionID != "" {
				sm.ID = m.SessionID
			}
			sm.Title = strings.TrimSpace(m.Title)
			sm.CreatedMS = m.CreatedAtMs
			sm.UpdatedMS = m.UpdatedAtMs
			if len(m.WorkspacePaths) > 0 {
				sm.Cwd = m.WorkspacePaths[0]
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "grok-session-model")); err == nil {
		sm.Model = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile(filepath.Join(dir, "grok-last-active-at")); err == nil {
		if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(b))); err == nil {
			if ms := t.UnixMilli(); ms > sm.UpdatedMS {
				sm.UpdatedMS = ms
			}
		}
	}
	for _, side := range []string{"meta.json", "usage.json", "grok-session-model", "grok-last-active-at", "session.sqlite-wal"} {
		if sst, err := os.Stat(filepath.Join(dir, side)); err == nil && sst.Mode().IsRegular() {
			if ms := sst.ModTime().UnixMilli(); ms > sm.Stamp {
				sm.Stamp = ms
			}
			if side != "session.sqlite-wal" {
				sm.Size += sst.Size()
			} else {
				sm.Size += sst.Size()
			}
		}
	}
	return sm, true
}

// ReadUpdatesMeta reads summary.json (if present) for a legacy updates.jsonl session.
func ReadUpdatesMeta(updatesPath string) (SessionMeta, bool) {
	st, err := os.Stat(updatesPath)
	if err != nil || !st.Mode().IsRegular() {
		return SessionMeta{}, false
	}
	dir := filepath.Dir(updatesPath)
	id := filepath.Base(dir)
	sm := SessionMeta{
		ID:     id,
		Layout: LayoutUpdates,
		Path:   updatesPath,
		Dir:    dir,
		Size:   st.Size(),
		Stamp:  st.ModTime().UnixMilli(),
	}
	// Parent folder name is URL-encoded cwd.
	if dec, err := url.PathUnescape(filepath.Base(filepath.Dir(dir))); err == nil && strings.HasPrefix(dec, "/") {
		sm.Cwd = dec
	}
	sumPath := filepath.Join(dir, "summary.json")
	if sst, err := os.Stat(sumPath); err == nil && sst.Mode().IsRegular() {
		sm.Size += sst.Size()
		if ms := sst.ModTime().UnixMilli(); ms > sm.Stamp {
			sm.Stamp = ms
		}
		if b, err := os.ReadFile(sumPath); err == nil {
			var s struct {
				Info struct {
					ID  string `json:"id"`
					Cwd string `json:"cwd"`
				} `json:"info"`
				CreatedAt      string `json:"created_at"`
				GeneratedTitle string `json:"generated_title"`
				SessionSummary string `json:"session_summary"`
				CurrentModel   string `json:"current_model_id"`
				Parent         string `json:"parent_session_id"`
				Kind           string `json:"session_kind"`
			}
			if json.Unmarshal(b, &s) == nil {
				if s.Info.ID != "" {
					sm.ID = s.Info.ID
				}
				if s.Info.Cwd != "" {
					sm.Cwd = s.Info.Cwd
				}
				sm.Title = strings.TrimSpace(s.GeneratedTitle)
				if sm.Title == "" {
					sm.Title = strings.TrimSpace(s.SessionSummary)
				}
				sm.Model = strings.TrimSpace(s.CurrentModel)
				if t, err := time.Parse(time.RFC3339Nano, s.CreatedAt); err == nil {
					sm.CreatedMS = t.UnixMilli()
				}
				if strings.HasPrefix(s.Kind, "subagent") {
					sm.IsSubagent = true
					sm.ParentSession = s.Parent
					sm.AgentType = s.Kind
				}
			}
		}
	}
	return sm, true
}

// Parse reads a Grok Build session (either agent-host session.sqlite or legacy
// updates.jsonl) and returns a transcript.Result for indexing.
// When isSubagent is true, parentSessionID names the root/parent session whose
// usage.json may hold this subagent's token rollup.
func Parse(path, sessionID, parentSessionID string, isSubagent bool) (transcript.Result, string, error) {
	if filepath.Base(path) == "session.sqlite" {
		res, _, agentType, err := parseAgentHost(path, sessionID, parentSessionID, isSubagent, false)
		return res, agentType, err
	}
	res, _, err := parseUpdates(path, sessionID, false)
	return res, "", err
}

// ReadRange reads a full Grok Build conversation as turns for `ccli log`,
// `ccli view`, and `ccli export`.
func ReadRange(path string) ([]conv.Turn, error) {
	if filepath.Base(path) == "session.sqlite" {
		_, turns, _, err := parseAgentHost(path, "", "", false, true)
		return turns, err
	}
	_, turns, err := parseUpdates(path, "", true)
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

// ---- agent-host session.sqlite parser ----

type ahUsage struct {
	Session struct {
		InputTokens         int64                  `json:"inputTokens"`
		OutputTokens        int64                  `json:"outputTokens"`
		CachedReadTokens    int64                  `json:"cachedReadTokens"`
		CacheCreationTokens int64                  `json:"cacheCreationTokens"`
		ReasoningTokens     int64                  `json:"reasoningTokens"`
		ModelCalls          int                    `json:"modelCalls"`
		PrimaryModelID      string                 `json:"primaryModelId"`
		ModelUsage          map[string]ahModelUse  `json:"modelUsage"`
	} `json:"session"`
	Turns []struct {
		TurnNumber          int                    `json:"turnNumber"`
		EndedAt             string                 `json:"endedAt"`
		TurnID              string                 `json:"turnId"`
		InputTokens         int64                  `json:"inputTokens"`
		OutputTokens        int64                  `json:"outputTokens"`
		CachedReadTokens    int64                  `json:"cachedReadTokens"`
		CacheCreationTokens int64                  `json:"cacheCreationTokens"`
		ReasoningTokens     int64                  `json:"reasoningTokens"`
		ModelCalls          int                    `json:"modelCalls"`
		PrimaryModelID      string                 `json:"primaryModelId"`
		ModelUsage          map[string]ahModelUse  `json:"modelUsage"`
	} `json:"turns"`
}

type ahModelUse struct {
	InputTokens         int64 `json:"inputTokens"`
	OutputTokens        int64 `json:"outputTokens"`
	CachedReadTokens    int64 `json:"cachedReadTokens"`
	CacheCreationTokens int64 `json:"cacheCreationTokens"`
	ReasoningTokens     int64 `json:"reasoningTokens"`
	ModelCalls          int   `json:"modelCalls"`
}

func (u ahModelUse) toUsage() transcript.Usage {
	// Grok's inputTokens includes cachedReadTokens + cacheCreationTokens.
	uncached := max(int64(0), u.InputTokens-u.CachedReadTokens-u.CacheCreationTokens)
	return transcript.Usage{
		Input:     uncached,
		Output:    u.OutputTokens,
		CacheRead: u.CachedReadTokens,
		Cache5m:   u.CacheCreationTokens,
	}
}

var (
	reUserQuery    = regexp.MustCompile(`(?s)<user_query>\s*(.*?)\s*</user_query>`)
	reTimestamp    = regexp.MustCompile(`(?s)<timestamp>\s*(.*?)\s*</timestamp>`)
	reSubagentName = regexp.MustCompile(`You are operating as the "([^"]+)" custom subagent`)
)

// parseAgentHost reads a Grok agent-host session.sqlite plus its sidecars.
// Note on subagent token attribution: Grok rolls a subagent's usage into the
// parent's usage.json as a separate turn entry whose turnId starts with
// "usage:<child-session-id>:" while leaving the child's own directory without
// a usage.json. We split those entries so the subagent's usage is attributed
// to the subagent row (not double-counted on the parent) when a child session
// parses, and skipped on the parent when that child exists as its own session.
func parseAgentHost(dbPath, sessionID, parentSessionID string, isSubagent, view bool) (transcript.Result, []conv.Turn, string, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "grok"
	dir := filepath.Dir(dbPath)
	if sessionID == "" {
		sessionID = filepath.Base(dir)
	}
	meta, _ := ReadAgentHostMeta(dir)
	if meta.Cwd != "" {
		res.Cwd = meta.Cwd
	}
	if meta.Title != "" {
		res.AITitle = meta.Title
	}
	if meta.CreatedMS > 0 {
		res.FirstTS = meta.CreatedMS
	}
	if meta.UpdatedMS > 0 {
		res.LastTS = meta.UpdatedMS
	}
	defaultModel := meta.Model

	db, err := sqlitero.Open(dbPath)
	if err != nil {
		return res, nil, "", err
	}
	defer db.Close()

	// Read manifest for latestRootBlobIdHex and turnModel for fallback model name.
	var rootHex string
	var rawManifest string
	if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = 'agentHost:sessionManifest'`).Scan(&rawManifest); err == nil {
		var m struct {
			LatestRootBlobIDHex string `json:"latestRootBlobIdHex"`
			CreatedAtMs         int64  `json:"createdAtMs"`
		}
		if json.Unmarshal([]byte(rawManifest), &m) == nil {
			rootHex = m.LatestRootBlobIDHex
			if res.FirstTS == 0 && m.CreatedAtMs > 0 {
				res.FirstTS = m.CreatedAtMs
			}
		}
	}
	if rootHex == "" {
		if b, err := os.ReadFile(filepath.Join(dir, "meta.json")); err == nil {
			var m struct {
				LatestRootBlobIDHex string `json:"latestRootBlobIdHex"`
			}
			if json.Unmarshal(b, &m) == nil {
				rootHex = m.LatestRootBlobIDHex
			}
		}
	}
	var rawTurnModel string
	if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = 'agentHost:turnModel'`).Scan(&rawTurnModel); err == nil {
		var tm struct {
			ModelID string `json:"modelId"`
		}
		if json.Unmarshal([]byte(rawTurnModel), &tm) == nil && tm.ModelID != "" && defaultModel == "" {
			defaultModel = tm.ModelID
		}
	}
	if res.AITitle == "" {
		var rawProj string
		if err := db.QueryRow(`SELECT value FROM ItemTable WHERE key = 'agentHost:listingProjection'`).Scan(&rawProj); err == nil {
			var lp struct {
				Title       string `json:"title"`
				UpdatedAtMs int64  `json:"updatedAtMs"`
			}
			if json.Unmarshal([]byte(rawProj), &lp) == nil {
				if lp.Title != "" {
					res.AITitle = lp.Title
				}
				if lp.UpdatedAtMs > res.LastTS {
					res.LastTS = lp.UpdatedAtMs
				}
			}
		}
	}

	var refs []string
	if rootHex != "" {
		var rootBlob []byte
		if err := db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key = ?`, "agentKv:blob:"+rootHex).Scan(&rootBlob); err == nil && len(rootBlob) > 0 {
			refs = parseRootBlobRefs(rootBlob)
		}
	}

	var turns []conv.Turn
	cur := 0
	var agentType string
	callIndex := map[string]*conv.Call{}
	modelSeen := ""

	for idx, hash := range refs {
		var blob []byte
		if err := db.QueryRow(`SELECT value FROM cursorDiskKV WHERE key = ?`, "agentKv:blob:"+hash).Scan(&blob); err != nil || len(blob) == 0 {
			continue
		}
		res.Lines++
		res.Consumed += int64(len(blob))
		if blob[0] != '{' {
			continue
		}
		var msg struct {
			Role    string          `json:"role"`
			ID      any             `json:"id"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(blob, &msg) != nil {
			res.Skipped++
			continue
		}
		switch msg.Role {
		case "system":
			if agentType == "" {
				if txt := extractPlainText(msg.Content); txt != "" {
					if m := reSubagentName.FindStringSubmatch(txt); m != nil {
						agentType = m[1]
					}
				}
			}
		case "user":
			rawText, images := extractUserContent(msg.Content)
			qs := reUserQuery.FindAllStringSubmatch(rawText, -1)
			if len(qs) == 0 {
				// System context (<user_info>, <git_status>, etc.)
				if view && strings.TrimSpace(rawText) != "" && cur > 0 {
					t := ensureTurn(&turns, cur, int64(idx))
					t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindContext, Label: "grok", Text: clipOutput(rawText)})
				}
				continue
			}
			var qb strings.Builder
			for _, q := range qs {
				if qb.Len() > 0 {
					qb.WriteByte('\n')
				}
				qb.WriteString(strings.TrimSpace(q[1]))
			}
			promptText := qb.String()
			when := parseGrokTimestamp(rawText)
			if when == 0 {
				when = meta.CreatedMS
			}
			if when > 0 {
				if res.FirstTS == 0 || when < res.FirstTS {
					res.FirstTS = when
				}
				if when > res.LastTS {
					res.LastTS = when
				}
			}
			cur++
			keep := promptText
			if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
				keep = string([]rune(keep)[:transcript.MaxPromptText])
			}
			res.Turns = append(res.Turns, transcript.Turn{
				Seq:    cur,
				Offset: int64(idx),
				TS:     when,
				Kind:   transcript.PromptHuman,
				Text:   keep,
				Chars:  utf8.RuneCountInString(promptText),
				Images: images,
			})
			res.TypedPrompts++
			if res.FirstPrompt == "" {
				res.FirstPrompt = promptText
			}
			if name, ok := transcript.CommandName(promptText); ok {
				res.Commands[name]++
			}
			if view {
				turns = append(turns, conv.Turn{
					Seq:     cur,
					Offset:  int64(idx),
					Speaker: Speaker,
					Entries: []conv.Entry{{
						Kind:   conv.KindPrompt,
						At:     msTime(when),
						Text:   promptText,
						Label:  transcript.PromptHuman,
						Images: images,
					}},
				})
			}
		case "assistant":
			blocks := parseAgentHostBlocks(msg.Content)
			t := ensureTurn(&turns, cur, int64(idx))
			for _, blk := range blocks {
				if blk.model != "" && modelSeen == "" {
					modelSeen = blk.model
				}
				switch blk.typ {
				case "reasoning":
					if view && strings.TrimSpace(blk.text) != "" {
						t.Entries = append(t.Entries, conv.Entry{
							Kind:  conv.KindThinking,
							Model: blk.model,
							Text:  blk.text,
						})
					}
				case "text":
					if view && strings.TrimSpace(blk.text) != "" {
						t.Entries = append(t.Entries, conv.Entry{
							Kind:  conv.KindText,
							Model: blk.model,
							Text:  blk.text,
						})
					}
				case "tool-call":
					c := &conv.Call{
						ID:      blk.toolCallID,
						Name:    blk.toolName,
						Input:   blk.args,
						Summary: summarizeTool(blk.toolName, blk.args),
					}
					if c.ID != "" {
						callIndex[c.ID] = c
					}
					res.ToolCalls++
					res.Tools[c.Name]++
					if cur > 0 {
						ts := turnStat(&res, cur)
						ts.ToolCalls++
					}
					// Track subagent spawn calls (CallDynamicTool / Task / Agent).
					if c.ID != "" && isSpawnTool(c.Name, c.Input) {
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
						t.Entries = append(t.Entries, conv.Entry{
							Kind:  conv.KindTool,
							Model: blk.model,
							Call:  c,
						})
					}
				}
			}
		case "tool":
			if !view {
				continue
			}
			for _, tr := range parseAgentHostToolResults(msg.Content) {
				if c, ok := callIndex[tr.toolCallID]; ok {
					c.Done = true
					c.IsError = tr.isError
					c.OutputLen = len(tr.output)
					c.Output = clipOutput(tr.output)
				}
			}
		}
	}

	if defaultModel == "" {
		defaultModel = modelSeen
	}

	// Load token usage from usage.json if present.
	// Grok writes per-turn usage to the root session's usage.json, including
	// subagent rollups tagged with turnId "usage:<child-session-id>:...".
	// When parsing a parent session, skip rollup entries whose child session
	// folder exists beside us; when parsing a subagent session, read those
	// rollup entries from the parent's usage.json so the subagent row carries
	// its own tokens without double-counting.
	hasUsage := false
	usagePath := filepath.Join(dir, "usage.json")
	if isSubagent {
		if _, err := os.Stat(usagePath); err != nil && parentSessionID != "" {
			cand := filepath.Join(filepath.Dir(dir), parentSessionID, "usage.json")
			if _, err := os.Stat(cand); err == nil {
				usagePath = cand
			} else {
				usagePath = ""
			}
		}
	}
	if usagePath != "" {
		if b, err := os.ReadFile(usagePath); err == nil {
			var u ahUsage
			if json.Unmarshal(b, &u) == nil {
				if defaultModel == "" && !isSubagent {
					defaultModel = u.Session.PrimaryModelID
				}
				if len(u.Turns) > 0 {
					var prevEnd int64
					for i, tu := range u.Turns {
						childID := subagentUsageChildID(tu.TurnID)
						if isSubagent {
							// When borrowing from parent's usage.json, keep only entries for this subagent.
							if filepath.Dir(usagePath) != dir && childID != sessionID {
								continue
							}
						} else if childID != "" && childID != sessionID {
							// Skip subagent rollups on the parent if the child session exists on disk.
							if _, err := os.Stat(filepath.Join(filepath.Dir(dir), childID, "session.sqlite")); err == nil {
								continue
							}
						}
						ts := parseRFC3339MS(tu.EndedAt)
						if ts == 0 {
							ts = res.LastTS
						}
						if ts > res.LastTS {
							res.LastTS = ts
						}
						turnSeq := tu.TurnNumber
						if turnSeq <= 0 {
							turnSeq = i + 1
						}
						if turnSeq > cur && cur > 0 {
							turnSeq = cur
						}
						if ts > 0 && turnSeq > 0 {
							st := turnStat(&res, turnSeq)
							if ts > st.LastTS {
								st.LastTS = ts
							}
							if turnSeq <= len(res.Turns) && res.Turns[turnSeq-1].TS > 0 && ts > res.Turns[turnSeq-1].TS {
								dur := ts - res.Turns[turnSeq-1].TS
								if dur > 0 && dur < int64(24*time.Hour/time.Millisecond) {
									st.DurationMS = dur
								}
							}
						}
						if prevEnd > 0 && ts > prevEnd {
							gap := ts - prevEnd
							if gap > 0 && gap < int64(transcript.ActiveGap/time.Millisecond) {
								res.ActiveMS += gap
								res.Activity[ts/3_600_000] += gap
							}
						}
						prevEnd = ts
						tid := tu.TurnID
						if tid == "" {
							tid = strconv.Itoa(i)
						}
						if len(tu.ModelUsage) > 0 {
							models := make([]string, 0, len(tu.ModelUsage))
							for m := range tu.ModelUsage {
								models = append(models, m)
							}
							sort.Strings(models)
							for _, m := range models {
								mu := tu.ModelUsage[m]
								usage := mu.toUsage()
								if usage.Input+usage.Output+usage.CacheRead+usage.Cache5m == 0 {
									continue
								}
								model := m
								// Grok sometimes tags subagent rollup under the parent's primary model;
								// prefer the subagent's own turnModel when it is known.
								if isSubagent && defaultModel != "" {
									model = defaultModel
								}
								hasUsage = true
								res.Responses = append(res.Responses, transcript.Response{
									Key:   fmt.Sprintf("grok:%s:%s:%s", sessionID, tid, model),
									TS:    ts,
									Model: model,
									Usage: usage,
									Turn:  turnSeq,
								})
							}
						} else {
							mu := ahModelUse{
								InputTokens:         tu.InputTokens,
								OutputTokens:        tu.OutputTokens,
								CachedReadTokens:    tu.CachedReadTokens,
								CacheCreationTokens: tu.CacheCreationTokens,
							}
							usage := mu.toUsage()
							if usage.Input+usage.Output+usage.CacheRead+usage.Cache5m > 0 {
								hasUsage = true
								m := tu.PrimaryModelID
								if isSubagent && defaultModel != "" {
									m = defaultModel
								}
								if m == "" {
									m = defaultModel
								}
								res.Responses = append(res.Responses, transcript.Response{
									Key:   fmt.Sprintf("grok:%s:%s:%s", sessionID, tid, m),
									TS:    ts,
									Model: m,
									Usage: usage,
									Turn:  turnSeq,
								})
							}
						}
					}
				} else if !isSubagent && len(u.Session.ModelUsage) > 0 {
					models := make([]string, 0, len(u.Session.ModelUsage))
					for m := range u.Session.ModelUsage {
						models = append(models, m)
					}
					sort.Strings(models)
					for _, m := range models {
						usage := u.Session.ModelUsage[m].toUsage()
						if usage.Input+usage.Output+usage.CacheRead+usage.Cache5m == 0 {
							continue
						}
						hasUsage = true
						res.Responses = append(res.Responses, transcript.Response{
							Key:   fmt.Sprintf("grok:%s:session:%s", sessionID, m),
							TS:    res.LastTS,
							Model: m,
							Usage: usage,
							Turn:  max(1, cur),
						})
					}
				}
			}
		}
	}

	// Compute active time from turn timestamps if usage.json didn't add any.
	if res.ActiveMS == 0 && len(res.Turns) > 0 {
		for i, tr := range res.Turns {
			if st := res.TurnStats[tr.Seq]; st != nil && st.DurationMS > 0 {
				d := min(st.DurationMS, int64(30*time.Minute/time.Millisecond))
				res.ActiveMS += d
				if tr.TS > 0 {
					res.Activity[tr.TS/3_600_000] += d
				}
			} else if i > 0 && tr.TS > res.Turns[i-1].TS {
				gap := tr.TS - res.Turns[i-1].TS
				if gap < int64(transcript.ActiveGap/time.Millisecond) {
					res.ActiveMS += gap
					res.Activity[tr.TS/3_600_000] += gap
				}
			}
		}
	}

	// If the session has turns or a known model but no usage.json (e.g. a
	// subagent or an active session), emit a model marker so the model column
	// still shows up.
	if !hasUsage && defaultModel != "" && (len(refs) > 0 || cur > 0 || isSubagent) {
		ts := res.FirstTS
		if ts == 0 {
			ts = res.LastTS
		}
		res.Responses = append(res.Responses, transcript.Response{
			Key:    "grok:" + sessionID + ":model",
			TS:     ts,
			Model:  defaultModel,
			Turn:   max(1, cur),
			Marker: true,
		})
	}
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, agentType, nil
}

// subagentUsageChildID extracts <child-session-id> from a Grok usage.json
// turnId of the form "usage:<child-session-id>:<rest>".
func subagentUsageChildID(turnID string) string {
	rest, ok := strings.CutPrefix(turnID, "usage:")
	if !ok {
		return ""
	}
	id, _, ok := strings.Cut(rest, ":")
	if !ok || id == "" {
		return ""
	}
	return id
}

// parseRootBlobRefs reads repeated field 1 (32-byte SHA-256 hashes) from the
// root protobuf blob in session.sqlite.
func parseRootBlobRefs(b []byte) []string {
	var out []string
	i := 0
	for i < len(b) {
		tag, n := readVarint(b[i:])
		if n <= 0 {
			break
		}
		i += n
		field, wire := tag>>3, tag&7
		switch wire {
		case 0:
			_, vn := readVarint(b[i:])
			if vn <= 0 {
				return out
			}
			i += vn
		case 2:
			ln, lnN := readVarint(b[i:])
			if lnN <= 0 || i+lnN+int(ln) > len(b) {
				return out
			}
			i += lnN
			val := b[i : i+int(ln)]
			i += int(ln)
			if field == 1 && len(val) == 32 {
				out = append(out, hex.EncodeToString(val))
			}
		case 1:
			if i+8 > len(b) {
				return out
			}
			i += 8
		case 5:
			if i+4 > len(b) {
				return out
			}
			i += 4
		default:
			return out
		}
	}
	return out
}

func readVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		c := b[i]
		v |= uint64(c&0x7f) << (7 * i)
		if c&0x80 == 0 {
			return v, i + 1
		}
	}
	return 0, 0
}

type ahBlock struct {
	typ        string
	text       string
	model      string
	toolCallID string
	toolName   string
	args       json.RawMessage
}

func parseAgentHostBlocks(raw json.RawMessage) []ahBlock {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return []ahBlock{{typ: "text", text: s}}
		}
		return nil
	}
	var arr []struct {
		Type            string          `json:"type"`
		Text            string          `json:"text"`
		ToolCallID      string          `json:"toolCallId"`
		ToolName        string          `json:"toolName"`
		Args            json.RawMessage `json:"args"`
		Input           json.RawMessage `json:"input"`
		ProviderOptions struct {
			Cursor struct {
				ModelName string `json:"modelName"`
			} `json:"cursor"`
		} `json:"providerOptions"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return nil
	}
	out := make([]ahBlock, 0, len(arr))
	for _, x := range arr {
		args := x.Args
		if len(args) == 0 {
			args = x.Input
		}
		out = append(out, ahBlock{
			typ:        x.Type,
			text:       x.Text,
			model:      x.ProviderOptions.Cursor.ModelName,
			toolCallID: x.ToolCallID,
			toolName:   x.ToolName,
			args:       args,
		})
	}
	return out
}

type ahToolResult struct {
	toolCallID string
	toolName   string
	output     string
	isError    bool
}

func parseAgentHostToolResults(raw json.RawMessage) []ahToolResult {
	var arr []struct {
		Type       string          `json:"type"`
		ToolCallID string          `json:"toolCallId"`
		ToolName   string          `json:"toolName"`
		IsError    bool            `json:"isError"`
		Result     json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return nil
	}
	var out []ahToolResult
	for _, x := range arr {
		if x.Type != "tool-result" && x.ToolCallID == "" {
			continue
		}
		var text string
		if len(x.Result) > 0 {
			var s string
			if json.Unmarshal(x.Result, &s) == nil {
				text = s
			} else {
				text = string(x.Result)
			}
		}
		out = append(out, ahToolResult{
			toolCallID: x.ToolCallID,
			toolName:   x.ToolName,
			output:     text,
			isError:    x.IsError,
		})
	}
	return out
}

func extractPlainText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	t, _ := extractUserContent(raw)
	return t
}

func extractUserContent(raw json.RawMessage) (string, int) {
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
	for _, bl := range arr {
		switch bl.Type {
		case "text", "input_text", "":
			if bl.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(bl.Text)
			}
		case "image", "image_url", "input_image":
			images++
		}
	}
	return b.String(), images
}

// ---- legacy updates.jsonl parser ----

type updatesLine struct {
	Timestamp any `json:"timestamp"`
	Params    struct {
		Update struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Status        string          `json:"status"`
			ToolCallID    string          `json:"toolCallId"`
			Title         string          `json:"title"`
			Kind          string          `json:"kind"`
			Content       json.RawMessage `json:"content"`
			RawInput      json.RawMessage `json:"rawInput"`
			RawOutput     json.RawMessage `json:"rawOutput"`
			Summary       string          `json:"summary_preview"`
			Meta          struct {
				HostTurn    bool `json:"hostTurn"`
				Hidden      bool `json:"hidden"`
				Synthetic   bool `json:"synthetic"`
				IsSynthetic bool `json:"isSynthetic"`
				IsMeta      bool `json:"isMeta"`
				Tool        struct {
					Name string `json:"name"`
				} `json:"x.ai/tool"`
			} `json:"_meta"`
			Usage *struct {
				ahModelUse
				ModelUsage map[string]ahModelUse `json:"modelUsage"`
			} `json:"usage"`
		} `json:"update"`
	} `json:"params"`
}

func parseUpdates(path, sessionID string, view bool) (transcript.Result, []conv.Turn, error) {
	res := transcript.NewResult(transcript.State{})
	res.Entrypoint = "grok"
	meta, _ := ReadUpdatesMeta(path)
	if sessionID == "" {
		sessionID = meta.ID
	}
	res.Cwd = meta.Cwd
	res.AITitle = meta.Title
	if meta.CreatedMS > 0 {
		res.FirstTS = meta.CreatedMS
	}

	f, err := os.Open(path)
	if err != nil {
		return res, nil, err
	}
	defer f.Close()

	var turns []conv.Turn
	cur := 0
	var prevTS int64
	var pendingRole, pendingKind string
	var pendingText strings.Builder
	var pendingOff, pendingTS int64
	var pendingHost bool
	callByID := map[string]*conv.Call{}
	respSeq := 0

	flushPending := func() {
		if pendingText.Len() == 0 {
			return
		}
		text := pendingText.String()
		pendingText.Reset()
		role, kind, off, ts, host := pendingRole, pendingKind, pendingOff, pendingTS, pendingHost
		pendingRole, pendingKind, pendingHost = "", "", false

		switch role {
		case "user":
			trimmed := strings.TrimSpace(text)
			if trimmed == "" {
				return
			}
			if host {
				if view {
					ensureTurn(&turns, cur, off).Entries = append(ensureTurn(&turns, cur, off).Entries, conv.Entry{
						Kind: conv.KindContext, At: msTime(ts), Label: "grok", Text: clipOutput(trimmed),
					})
				}
				return
			}
			cur++
			keep := trimmed
			if utf8.RuneCountInString(keep) > transcript.MaxPromptText {
				keep = string([]rune(keep)[:transcript.MaxPromptText])
			}
			res.Turns = append(res.Turns, transcript.Turn{
				Seq:    cur,
				Offset: off,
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
					Offset:  off,
					Speaker: Speaker,
					Entries: []conv.Entry{{Kind: conv.KindPrompt, At: msTime(ts), Text: trimmed, Label: transcript.PromptHuman}},
				})
			}
		case "assistant":
			if !view || strings.TrimSpace(text) == "" {
				return
			}
			t := ensureTurn(&turns, cur, off)
			if kind == "thinking" {
				t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindThinking, At: msTime(ts), Text: text})
			} else {
				t.Entries = append(t.Entries, conv.Entry{Kind: conv.KindText, At: msTime(ts), Text: text})
			}
		}
	}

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
		var l updatesLine
		if json.Unmarshal(trimmed, &l) != nil {
			res.Skipped++
			if err == io.EOF {
				break
			}
			continue
		}
		u := l.Params.Update
		if u.SessionUpdate == "hook_execution" || u.Meta.Hidden {
			if err == io.EOF {
				break
			}
			continue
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

		switch u.SessionUpdate {
		case "user_message_chunk":
			host := u.Meta.HostTurn || u.Meta.Synthetic || u.Meta.IsSynthetic || u.Meta.IsMeta
			txt := extractUpdateText(u.Content)
			if txt != "" {
				if pendingRole != "user" || pendingKind != "text" || pendingHost != host {
					flushPending()
					pendingRole, pendingKind, pendingOff, pendingTS, pendingHost = "user", "text", start, ts, host
				}
				pendingText.WriteString(txt)
			}
		case "agent_message_chunk":
			txt := extractUpdateText(u.Content)
			if txt != "" {
				if pendingRole != "assistant" || pendingKind != "text" {
					flushPending()
					pendingRole, pendingKind, pendingOff, pendingTS = "assistant", "text", start, ts
				}
				pendingText.WriteString(txt)
			}
		case "agent_thought_chunk":
			txt := extractUpdateText(u.Content)
			if txt != "" {
				if pendingRole != "assistant" || pendingKind != "thinking" {
					flushPending()
					pendingRole, pendingKind, pendingOff, pendingTS = "assistant", "thinking", start, ts
				}
				pendingText.WriteString(txt)
			}
		case "tool_call":
			flushPending()
			name := u.Meta.Tool.Name
			if name == "" {
				name = u.Title
			}
			if name == "" {
				name = u.Kind
			}
			if name == "" {
				name = "tool"
			}
			c := &conv.Call{
				ID:      u.ToolCallID,
				Name:    name,
				Input:   u.RawInput,
				Summary: summarizeTool(name, u.RawInput),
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
				ensureTurn(&turns, cur, start).Entries = append(ensureTurn(&turns, cur, start).Entries, conv.Entry{
					Kind: conv.KindTool, At: msTime(ts), Call: c,
				})
			}
		case "tool_call_update":
			if !isToolFinished(u.Status) {
				break
			}
			flushPending()
			if c, ok := callByID[u.ToolCallID]; ok && view {
				out := extractUpdateToolOutput(u.Content, u.RawOutput)
				c.Done = true
				c.IsError = u.Status == "failed" || u.Status == "error"
				c.OutputLen = len(out)
				c.Output = clipOutput(out)
			}
		case "compaction_checkpoint", "auto_compact_completed":
			flushPending()
			if view && strings.TrimSpace(u.Summary) != "" {
				ensureTurn(&turns, cur, start).Entries = append(ensureTurn(&turns, cur, start).Entries, conv.Entry{
					Kind: conv.KindNotice, At: msTime(ts), Label: "compact summary", Text: strings.TrimSpace(u.Summary),
				})
			}
		case "turn_completed":
			flushPending()
			if u.Usage != nil {
				respSeq++
				if len(u.Usage.ModelUsage) > 0 {
					models := make([]string, 0, len(u.Usage.ModelUsage))
					for m := range u.Usage.ModelUsage {
						models = append(models, m)
					}
					sort.Strings(models)
					for _, m := range models {
						usage := u.Usage.ModelUsage[m].toUsage()
						if usage.Input+usage.Output+usage.CacheRead+usage.Cache5m == 0 {
							continue
						}
						res.Responses = append(res.Responses, transcript.Response{
							Key:   fmt.Sprintf("grok:%s:%d:%s", sessionID, respSeq, m),
							TS:    ts,
							Model: m,
							Usage: usage,
							Turn:  cur,
						})
					}
				} else {
					usage := u.Usage.toUsage()
					if usage.Input+usage.Output+usage.CacheRead+usage.Cache5m > 0 {
						model := meta.Model
						if model == "" {
							model = "grok"
						}
						res.Responses = append(res.Responses, transcript.Response{
							Key:   fmt.Sprintf("grok:%s:%d:%s", sessionID, respSeq, model),
							TS:    ts,
							Model: model,
							Usage: usage,
							Turn:  cur,
						})
					}
				}
			}
		}
		if err == io.EOF {
			break
		}
	}
	flushPending()
	res.State.Turn = cur
	if !view {
		turns = nil
	}
	return res, turns, nil
}

func isToolFinished(status string) bool {
	switch status {
	case "completed", "failed", "error", "cancelled", "canceled":
		return true
	}
	return false
}

func extractUpdateText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '[' {
		t, _ := extractUserContent(raw)
		return t
	}
	var obj struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return ""
	}
	if obj.Type == "content" && len(obj.Content) > 0 {
		return extractUpdateText(obj.Content)
	}
	return obj.Text
}

func extractUpdateToolOutput(content, rawOutput json.RawMessage) string {
	if s := extractUpdateText(content); strings.TrimSpace(s) != "" {
		return s
	}
	if len(rawOutput) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(rawOutput, &m) == nil {
		for _, k := range []string{"output_for_prompt", "output", "text"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	var s string
	if json.Unmarshal(rawOutput, &s) == nil {
		return s
	}
	return string(rawOutput)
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
		return parseRFC3339MS(x)
	}
	return 0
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

// parseGrokTimestamp parses `<timestamp>Thursday, Dec 10, 2026, 8:24 AM (UTC-8)</timestamp>`.
func parseGrokTimestamp(text string) int64 {
	m := reTimestamp.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	s := strings.TrimSpace(m[1])
	i := strings.LastIndex(s, "(")
	if i < 0 {
		return 0
	}
	z := strings.Trim(s[i:], "() \t")
	s = strings.TrimSpace(s[:i])
	if !strings.HasPrefix(z, "UTC") {
		return 0
	}
	off, ok := parseUTCOffset(z)
	if !ok {
		return 0
	}
	if ci := strings.Index(s, ","); ci >= 0 {
		s = strings.TrimSpace(s[ci+1:])
	}
	t, err := time.ParseInLocation("Jan 2, 2006, 3:04 PM", s, time.FixedZone(z, off))
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

func parseUTCOffset(z string) (int, bool) {
	z = strings.TrimPrefix(z, "UTC")
	if z == "" || z == "Z" {
		return 0, true
	}
	sign := 1
	switch z[0] {
	case '-':
		sign = -1
		z = z[1:]
	case '+':
		z = z[1:]
	default:
		return 0, false
	}
	hours, mins := 0, 0
	var err error
	if i := strings.IndexByte(z, ':'); i >= 0 {
		hours, err = strconv.Atoi(z[:i])
		if err != nil {
			return 0, false
		}
		mins, err = strconv.Atoi(z[i+1:])
	} else {
		hours, err = strconv.Atoi(z)
	}
	if err != nil {
		return 0, false
	}
	return sign * (hours*3600 + mins*60), true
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

func isSpawnTool(name string, raw json.RawMessage) bool {
	switch name {
	case "Agent", "Task", "Subagent", "subagent":
		return true
	case "CallDynamicTool":
		var m struct {
			ToolName  string `json:"toolName"`
			Namespace string `json:"namespace"`
		}
		if json.Unmarshal(raw, &m) == nil {
			return strings.Contains(strings.ToLower(m.ToolName), "agent") ||
				strings.Contains(strings.ToLower(m.ToolName), "task") ||
				strings.Contains(strings.ToLower(m.Namespace), "subagent")
		}
		return bytes.Contains(raw, []byte(`"prompt"`)) && bytes.Contains(raw, []byte(`"description"`))
	}
	return false
}

func summarizeTool(name string, raw json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		// Unwrap CallDynamicTool {arguments: {...}}
		if args, ok := m["arguments"].(map[string]any); ok {
			for _, k := range []string{"description", "command", "path", "file_path", "pattern", "query", "url"} {
				if s, ok := args[k].(string); ok && s != "" {
					return clipSummary(name, s)
				}
			}
		}
		for _, k := range []string{"command", "cmd", "path", "file_path", "target_file", "glob_pattern", "pattern", "query", "url", "description"} {
			if s, ok := m[k].(string); ok && s != "" {
				return clipSummary(name, s)
			}
		}
	}
	return name
}

func clipSummary(name, s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 80 {
		s = string([]rune(s)[:80])
	}
	return name + " " + s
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
