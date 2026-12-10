package index

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lr00rl/ccli/internal/account"
	"github.com/lr00rl/ccli/internal/droid"
	"github.com/lr00rl/ccli/internal/gemini"
	"github.com/lr00rl/ccli/internal/grok"
	"github.com/lr00rl/ccli/internal/kimi"
	"github.com/lr00rl/ccli/internal/opencode"
	"github.com/lr00rl/ccli/internal/pi"
	"github.com/lr00rl/ccli/internal/store"
)

// scanGrok discovers Grok Build sessions from both:
//   - <dir>/agent-host/sessions/<id>/session.sqlite (current agent-host layout)
//   - <dir>/sessions/<url-encoded-cwd>/<id>/updates.jsonl (legacy updates layout)
func scanGrok(a account.Account) ([]discovered, error) {
	var found []discovered
	seenID := map[string]bool{}

	// 1) agent-host layout
	ahRoot := filepath.Join(a.Dir, "agent-host", "sessions")
	if ents, err := os.ReadDir(ahRoot); err == nil {
		links := grok.ReadDaemonLinks(a.Dir)
		projParents := grok.ProjectSubagentParents(a.Dir)
		for _, e := range ents {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(ahRoot, e.Name())
			sm, ok := grok.ReadAgentHostMeta(dir)
			if !ok {
				continue
			}
			kind, session, agent, toolUse := "main", sm.ID, "", ""
			if lk, ok := links[sm.ID]; ok && lk.RootSession != "" && lk.RootSession != sm.ID {
				kind, session, agent, toolUse = "subagent", lk.RootSession, sm.ID, lk.ToolCallID
			} else if parent := projParents[sm.ID]; parent != "" && parent != sm.ID {
				kind, session, agent = "subagent", parent, sm.ID
			}
			// A subagent's token rollup lives in its parent's usage.json, so track
			// changes to that file in the subagent's stamp too.
			if kind == "subagent" && session != "" {
				if ust, err := os.Stat(filepath.Join(ahRoot, session, "usage.json")); err == nil && ust.Mode().IsRegular() {
					sm.Stamp = max(sm.Stamp, ust.ModTime().UnixMilli())
					sm.Size += ust.Size()
				}
			}
			seenID[sm.ID] = true
			found = append(found, discovered{
				tool:      account.Grok,
				cwd:       sm.Cwd,
				title:     sm.Title,
				model:     sm.Model,
				started:   sm.CreatedMS,
				ended:     sm.UpdatedMS,
				toolUse:   toolUse,
				agentType: sm.AgentType,
				file: store.File{
					Path:       sm.Path,
					Account:    a.Name,
					SessionID:  session,
					ProjectKey: sm.Cwd,
					Kind:       kind,
					AgentID:    agent,
					Size:       sm.Size,
					MTime:      sm.Stamp,
					Born:       sm.CreatedMS,
				},
			})
		}
	}

	// 2) legacy updates.jsonl layout
	upRoot := filepath.Join(a.Dir, "sessions")
	paths, _ := filepath.Glob(filepath.Join(upRoot, "*", "*", "updates.jsonl"))
	parentOf := map[string]string{}
	if subs, _ := filepath.Glob(filepath.Join(upRoot, "*", "*", "subagents", "*")); len(subs) > 0 {
		for _, p := range subs {
			child := strings.TrimSuffix(filepath.Base(p), ".json")
			parentOf[child] = filepath.Base(filepath.Dir(filepath.Dir(p)))
		}
	}
	for _, p := range paths {
		sm, ok := grok.ReadUpdatesMeta(p)
		if !ok || seenID[sm.ID] {
			continue
		}
		kind, session, agent := "main", sm.ID, ""
		if sm.IsSubagent {
			parent := sm.ParentSession
			if parent == "" {
				parent = parentOf[sm.ID]
			}
			if parent != "" && parent != sm.ID {
				kind, session, agent = "subagent", parent, sm.ID
			}
		}
		seenID[sm.ID] = true
		found = append(found, discovered{
			tool:      account.Grok,
			cwd:       sm.Cwd,
			title:     sm.Title,
			model:     sm.Model,
			started:   sm.CreatedMS,
			ended:     sm.UpdatedMS,
			agentType: sm.AgentType,
			file: store.File{
				Path:       sm.Path,
				Account:    a.Name,
				SessionID:  session,
				ProjectKey: sm.Cwd,
				Kind:       kind,
				AgentID:    agent,
				Size:       sm.Size,
				MTime:      sm.Stamp,
				Born:       sm.CreatedMS,
			},
		})
	}
	return found, nil
}

// scanGemini discovers Gemini CLI chat sessions under <dir>/tmp/*/chats/session-*.json[l].
func scanGemini(a account.Account) ([]discovered, error) {
	tmpRoot := filepath.Join(a.Dir, "tmp")
	bySlug, byHash := gemini.ProjectDirs(a.Dir)
	var found []discovered
	seenID := map[string]discovered{}
	for _, pat := range []string{"*/chats/session-*.json", "*/chats/session-*.jsonl"} {
		matches, _ := filepath.Glob(filepath.Join(tmpRoot, pat))
		for _, p := range matches {
			st, err := os.Stat(p)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			h, ok := gemini.ReadHeader(p)
			if !ok || h.SessionID == "" {
				continue
			}
			projDir := filepath.Dir(filepath.Dir(p))
			cwd := gemini.ResolveCwd(a.Dir, projDir, bySlug, byHash)
			sf := storeFile(a, p, h.SessionID, "main", "", st)
			sf.ProjectKey = filepath.Base(projDir)
			d := discovered{
				tool: account.Gemini,
				cwd:  cwd,
				file: sf,
			}
			// Gemini CLI can leave multiple snapshot files sharing a sessionId
			// (e.g. reopened sessions); keep the newest file per sessionId.
			if prev, exists := seenID[h.SessionID]; !exists || d.file.MTime >= prev.file.MTime {
				seenID[h.SessionID] = d
			}
		}
	}
	for _, d := range seenID {
		found = append(found, d)
	}
	return found, nil
}

// scanKimi discovers Kimi Code / kimi-cli sessions under <dir>/sessions/.
// Supports both Python kimi-cli (<hash>/<id>/wire.jsonl + subagents/<agent>/wire.jsonl)
// and TS Kimi Code (<slug>/<id>/agents/main/wire.jsonl + agents/<agent>/wire.jsonl).
func scanKimi(a account.Account) ([]discovered, error) {
	hm := kimi.ReadHomeMeta(a.Dir)
	sessRoot := filepath.Join(a.Dir, "sessions")
	var found []discovered

	// 1) Python kimi-cli layout: sessions/<hash>/<id>/wire.jsonl
	mainWires, _ := filepath.Glob(filepath.Join(sessRoot, "*", "*", "wire.jsonl"))
	for _, p := range mainWires {
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		sessDir := filepath.Dir(p)
		id := filepath.Base(sessDir)
		hash := filepath.Base(filepath.Dir(sessDir))
		sm := kimi.ReadState(sessDir)
		cwd := sm.Cwd
		if cwd == "" {
			cwd = hm.ByHash[hash]
		}
		if cwd == "" {
			cwd = hm.BySessionID[id]
		}
		sf := storeFile(a, p, id, "main", "", st)
		sf.ProjectKey = hash
		if sst, err := os.Stat(filepath.Join(sessDir, "state.json")); err == nil && sst.Mode().IsRegular() {
			sf.Size += sst.Size()
			sf.MTime = max(sf.MTime, sst.ModTime().UnixMilli())
		}
		title := sm.CustomTitle
		if title == "" {
			title = sm.Title
		}
		found = append(found, discovered{
			tool:    account.Kimi,
			cwd:     cwd,
			title:   title,
			model:   hm.Model,
			started: sm.CreatedMS,
			file:    sf,
		})

		// Subagents under sessions/<hash>/<id>/subagents/<agent>/wire.jsonl
		subWires, _ := filepath.Glob(filepath.Join(sessDir, "subagents", "*", "wire.jsonl"))
		for _, sp := range subWires {
			sst, err := os.Stat(sp)
			if err != nil || !sst.Mode().IsRegular() {
				continue
			}
			subDir := filepath.Dir(sp)
			agentID := filepath.Base(subDir)
			smeta := kimi.ReadSubagentMeta(subDir)
			if smeta.AgentID != "" {
				agentID = smeta.AgentID
			}
			ssf := storeFile(a, sp, id, "subagent", agentID, sst)
			ssf.ProjectKey = hash
			found = append(found, discovered{
				tool:      account.Kimi,
				cwd:       cwd,
				title:     smeta.Description,
				model:     hm.Model,
				agentType: smeta.SubagentTyp,
				file:      ssf,
			})
		}
	}

	// 2) TypeScript Kimi Code layout: sessions/<slug>/<id>/agents/<agent>/wire.jsonl
	v2Wires, _ := filepath.Glob(filepath.Join(sessRoot, "*", "*", "agents", "*", "wire.jsonl"))
	for _, p := range v2Wires {
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		agentDir := filepath.Dir(p)
		agentName := filepath.Base(agentDir)
		sessDir := filepath.Dir(filepath.Dir(agentDir))
		id := filepath.Base(sessDir)
		hash := filepath.Base(filepath.Dir(sessDir))
		sm := kimi.ReadState(sessDir)
		cwd := sm.Cwd
		if cwd == "" {
			cwd = hm.BySessionID[id]
		}
		if cwd == "" {
			cwd = hm.ByHash[hash]
		}
		kind, agentID := "main", ""
		if agentName != "main" {
			kind, agentID = "subagent", agentName
		}
		sf := storeFile(a, p, id, kind, agentID, st)
		sf.ProjectKey = hash
		if kind == "main" {
			if sst, err := os.Stat(filepath.Join(sessDir, "state.json")); err == nil && sst.Mode().IsRegular() {
				sf.Size += sst.Size()
				sf.MTime = max(sf.MTime, sst.ModTime().UnixMilli())
			}
		}
		title := sm.CustomTitle
		if title == "" {
			title = sm.Title
		}
		found = append(found, discovered{
			tool:    account.Kimi,
			cwd:     cwd,
			title:   title,
			model:   hm.Model,
			started: sm.CreatedMS,
			file:    sf,
		})
	}
	return found, nil
}

// scanOpenCode discovers OpenCode sessions from opencode.db (v1/v2) or storage/session/.
func scanOpenCode(a account.Account) ([]discovered, error) {
	heads, err := opencode.List(a.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var found []discovered
	for _, h := range heads {
		kind, session, agent := "main", h.ID, ""
		if h.ParentID != "" && h.ParentID != h.ID {
			kind, session, agent = "subagent", h.ParentID, h.ID
		}
		stamp := h.Updated
		if stamp == 0 {
			stamp = h.Created
		}
		if stamp == 0 {
			stamp = 1
		}
		found = append(found, discovered{
			tool:    account.OpenCode,
			cwd:     h.Cwd,
			title:   h.Title,
			started: h.Created,
			ended:   h.Updated,
			file: store.File{
				Path:       h.Path,
				Account:    a.Name,
				SessionID:  session,
				ProjectKey: h.Cwd,
				Kind:       kind,
				AgentID:    agent,
				Size:       h.MsgCount,
				MTime:      stamp,
				Born:       h.Created,
				HeadHash:   fmt.Sprintf("%d:%d", h.MsgCount, stamp),
			},
		})
	}
	return found, nil
}

// scanOmp discovers oh-my-pi sessions under <dir>/sessions/<cwd>/<time>_<id>.jsonl
// and nested subagent JSONL files inside <time>_<id>/.
func scanOmp(a account.Account) ([]discovered, error) {
	root := filepath.Join(a.Dir, "sessions")
	var found []discovered
	mainByDir := map[string]string{} // stem dir path -> main session id

	// Pass 1: top-level <cwd>/<time>_<id>.jsonl files.
	mainFiles, _ := filepath.Glob(filepath.Join(root, "*", "*.jsonl"))
	for _, p := range mainFiles {
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		h, ok := pi.ReadHeader(p)
		if !ok {
			continue
		}
		stem := strings.TrimSuffix(p, ".jsonl")
		mainByDir[stem] = h.ID
		found = append(found, discovered{
			tool: account.Omp,
			cwd:  h.Cwd,
			file: storeFile(a, p, h.ID, "main", "", st),
		})
	}

	// Pass 2: subagent/advisor files under each session's stem directory.
	for stem, parentID := range mainByDir {
		if _, err := os.Stat(stem); err != nil {
			continue
		}
		_ = filepath.WalkDir(stem, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if d.Name() == "btw-history" {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() || filepath.Ext(d.Name()) != ".jsonl" {
				return nil
			}
			h, ok := pi.ReadHeader(path)
			if !ok {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				return nil
			}
			found = append(found, discovered{
				tool:      account.Omp,
				cwd:       h.Cwd,
				agentType: "subagent",
				file:      storeFile(a, path, parentID, "subagent", h.ID, st),
			})
			return nil
		})
	}
	return found, nil
}

// scanDroid discovers Factory Droid sessions under <dir>/sessions/*.jsonl and
// <dir>/sessions/*/*.jsonl along with companion .settings.json files.
func scanDroid(a account.Account) ([]discovered, error) {
	root := filepath.Join(a.Dir, "sessions")
	aFiles, _ := filepath.Glob(filepath.Join(root, "*.jsonl"))
	bFiles, _ := filepath.Glob(filepath.Join(root, "*", "*.jsonl"))
	var found []discovered
	for _, p := range append(aFiles, bFiles...) {
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		h, ok := droid.ReadHeader(p)
		if !ok {
			continue
		}
		kind, session, agent := "main", h.ID, ""
		if h.Calling != "" && h.Calling != h.ID {
			kind, session, agent = "subagent", h.Calling, h.ID
		}
		sf := storeFile(a, p, session, kind, agent, st)
		sf.ProjectKey = h.Cwd
		if sst, err := os.Stat(droid.SettingsPath(p)); err == nil && sst.Mode().IsRegular() {
			sf.Size += sst.Size()
			sf.MTime = max(sf.MTime, sst.ModTime().UnixMilli())
		}
		found = append(found, discovered{
			tool:  account.Droid,
			cwd:   h.Cwd,
			title: h.Title,
			file:  sf,
		})
	}
	return found, nil
}
