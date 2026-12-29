// Package convert converts Claude Code sessions into the Agent Session
// Format. docs/formats/claudecode.md is the mapping and lists every
// finding code it reports.
package convert

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/claudecode"
	"github.com/ChristopherDavenport/agentsession"
)

// Source is the format name and the namespace of every extension
// member and custom entry this converter writes.
const Source = "claudecode"

// Harness is the harness name converted sessions record.
const Harness = "claude-code"

// Options tune a conversion. The zero value keeps everything.
type Options struct {
	// Slim drops what the model never saw and the session format has
	// no member for, rather than keeping it in namespaced members and
	// custom entries: the toolUseResult sidecar, line members the
	// converter does not map, attachment payloads beside their
	// rendering, the request log and file-history checkpoints. Each
	// drop is still reported.
	Slim bool
	// Derive writes the entries the module's derivation rules infer
	// from the converted path, each marked agentimport:derived: a Bash
	// call's published refs (docs/plans/agentimport.md).
	Derive bool
}

// ConvertFile reads the session whose main transcript is path, with its
// sub-agents, and converts it.
func ConvertFile(path string, opts Options) (*agentimport.Result, error) {
	res, err := convertFileReport(path, opts)
	res.ScrubIdentity()
	return res, err
}

func convertFileReport(path string, opts Options) (*agentimport.Result, error) {
	s, err := claudecode.Open(path)
	if err != nil {
		return nil, err
	}
	return Convert(s, opts)
}

// Convert converts a session: the main transcript becomes the first
// session of the result, and each sub-agent a session of its own after
// the session that spawned it.
func Convert(s *claudecode.Session, opts Options) (*agentimport.Result, error) {
	res, err := convertReport(s, opts)
	res.ScrubIdentity()
	return res, err
}

func convertReport(s *claudecode.Session, opts Options) (*agentimport.Result, error) {
	cv := &conversion{opts: opts, report: agentimport.NewReport(Source), session: s}
	cv.children = map[string][]*claudecode.Agent{}
	cv.done = map[*claudecode.Agent]bool{}
	cv.agentNo = map[*claudecode.Agent]int{}
	cv.byID = map[string]*claudecode.Agent{}
	cv.sessionOf = map[*claudecode.Agent]string{}
	for i, a := range s.Agents {
		cv.agentNo[a] = i + 1
		// An agent directly under subagents/, which comes first, keeps
		// its ID from a workflow's of the same.
		if cv.byID[a.ID] == nil {
			cv.byID[a.ID] = a
		}
	}
	for _, a := range s.Agents {
		if a.Transcript == nil {
			cv.report.Addf(agentimport.Dropped, "claudecode/agent-meta-only", cv.agentFile(a), 0,
				"sub-agent %s has a meta file and no transcript", cv.agentName(a))
			continue
		}
		// A workflow's agents are linked by their run, not as sub-agents.
		if a.Workflow != "" {
			continue
		}
		parent := ""
		if a.Meta != nil {
			parent = a.Meta.ParentAgentID
		}
		cv.children[parent] = append(cv.children[parent], a)
	}
	cv.unread()
	cv.matchWorkflows()
	cv.placeJournals()
	sessions, _, err := cv.transcript(s.Main, "", target{id: s.ID})
	if err != nil {
		return nil, err
	}
	// An agent no converted transcript linked to a call is a session of
	// its own, provenance alone naming the session it came from. One
	// whose parent agent is waiting goes after it, so the parent can
	// link it.
	for {
		progress := false
		for _, a := range s.Agents {
			if a.Transcript == nil || cv.done[a] {
				continue
			}
			p := cv.parentOf(a)
			if p != nil && cv.waiting(p) {
				continue
			}
			// The session it came from: its parent agent's, when that
			// was converted, else the main one.
			parentID, parentTr := s.ID, s.Main
			if p != nil && cv.sessionOf[p] != "" {
				parentID, parentTr = cv.sessionOf[p], p.Transcript
			}
			id := agentsession.SubsessionID(parentID, "agent-"+a.ID)
			if a.Workflow != "" {
				id = workflowSessionID(parentID, a)
				cv.report.Addf(agentimport.Lossy, "claudecode/workflow-unmatched", cv.agentFile(a), 0,
					"no Workflow call is known to have launched the run of sub-agent %s; it is a session with parent_session alone", cv.agentName(a))
			} else {
				cv.report.Addf(agentimport.Lossy, "claudecode/agent-unlinked", cv.agentFile(a), 0,
					"no call in the transcripts spawned sub-agent %s; it is a session with parent_session alone", cv.agentName(a))
			}
			more, _, err := cv.transcript(a.Transcript, cv.agentFile(a), target{
				id: id, parent: parentID, agent: a, parentTr: parentTr,
			})
			if err != nil {
				return nil, err
			}
			sessions = append(sessions, more...)
			progress = true
		}
		if !progress {
			break
		}
	}
	return &agentimport.Result{Report: cv.report, Sessions: sessions}, nil
}

// parentOf is the agent whose session a came from: the one whose
// transcript holds the call that launched its workflow run, or the one
// its meta file names; nil for the main session.
func (cv *conversion) parentOf(a *claudecode.Agent) *claudecode.Agent {
	if call, ok := cv.launchedBy[a]; ok {
		return call.owner
	}
	if a.Meta != nil && a.Meta.ParentAgentID != "" {
		return cv.byID[a.Meta.ParentAgentID]
	}
	return nil
}

// waiting reports whether agent a has a transcript not yet converted,
// whose conversion may link its children.
func (cv *conversion) waiting(a *claudecode.Agent) bool {
	return a.Transcript != nil && !cv.done[a]
}

// conversion is one Convert call across the main transcript and its
// agents.
type conversion struct {
	opts    Options
	report  *agentimport.Report
	session *claudecode.Session
	// children lists the agents by the agent that spawned them, "" for
	// the main transcript, and byID finds an agent by its ID.
	children map[string][]*claudecode.Agent
	byID     map[string]*claudecode.Agent
	done     map[*claudecode.Agent]bool
	// sessionOf maps an agent to the session it became.
	sessionOf map[*claudecode.Agent]string
	// agentNo numbers the sub-agents in the session's order, so the
	// report names an agent's file without its ID, an identity value.
	agentNo map[*claudecode.Agent]int
	// launchedBy maps a workflow's agent to the call that launched it,
	// and records holds the journal records each session takes, nil
	// being the main one's.
	launchedBy map[*claudecode.Agent]callRef
	records    map[*claudecode.Agent][]journalRecord
}

// agentFile names a sub-agent's transcript in the report:
// subagents/agent-#<n>, the agent's place among the session's, never
// its ID, under its workflow run's place when it has one.
func (cv *conversion) agentFile(a *claudecode.Agent) string {
	dir := "subagents"
	if a.Workflow != "" {
		dir = cv.workflowDir(a.Workflow)
	}
	return fmt.Sprintf("%s/agent-#%d", dir, cv.agentNo[a])
}

// agentName names a sub-agent in a finding's detail, by its place.
func (cv *conversion) agentName(a *claudecode.Agent) string {
	return fmt.Sprintf("#%d", cv.agentNo[a])
}

// target is the session a transcript becomes.
type target struct {
	id string
	// parent and spawnedBy are set for an agent's session.
	parent    string
	spawnedBy string
	agent     *claudecode.Agent
	// parentTr is the transcript of the session that spawned the
	// agent, whose responses a fork's transcript opens with a copy of.
	parentTr *claudecode.Transcript
}

// transcript converts one transcript into the session t names, and
// each agent its calls spawned. It returns the session and then every
// session it spawned, each before its own descendants, and the entry
// the session's leaf is.
func (cv *conversion) transcript(tr *claudecode.Transcript, file string, t target) ([]*agentsession.Session, string, error) {
	if t.agent != nil {
		cv.done[t.agent] = true
		cv.sessionOf[t.agent] = t.id
	}
	h, err := cv.header(tr, file, t)
	if err != nil {
		return nil, "", err
	}
	b := agentimport.NewBuilder(h, Source, cv.report)
	b.File = file
	c := newConverter(cv, tr, file, t, b)
	if err := c.run(); err != nil {
		return nil, "", fmt.Errorf("%s: %w", displayFile(file), err)
	}
	read, err := agentimport.Finish(b.S)
	if err != nil {
		return nil, "", fmt.Errorf("%s: converted session does not verify: %w", displayFile(file), err)
	}
	out := []*agentsession.Session{read}
	for _, ch := range c.spawned {
		if ch.sessions == nil {
			more, _, err := cv.transcript(ch.agent.Transcript, cv.agentFile(ch.agent), target{
				id: ch.id, parent: t.id, spawnedBy: ch.spawnedBy, agent: ch.agent, parentTr: tr,
			})
			if err != nil {
				return nil, "", err
			}
			ch.sessions = more
		}
		out = append(out, ch.sessions...)
	}
	return out, b.Resume(), nil
}

func displayFile(file string) string {
	if file == "" {
		return "main transcript"
	}
	return file
}

// header builds a session header from a transcript: the earliest
// timestamp, the first working directory and version, the source.
func (cv *conversion) header(tr *claudecode.Transcript, file string, t target) (agentsession.Header, error) {
	h := agentsession.Header{ID: t.id, ParentSession: t.parent, SpawnedBy: t.spawnedBy}
	var created time.Time
	for _, l := range tr.Lines {
		if ts := l.Time(); !ts.IsZero() && (created.IsZero() || ts.Before(created)) {
			created = ts
		}
		if h.CWD == "" && l.CWD != "" {
			h.CWD = l.CWD
		}
		if h.Harness == nil && l.Version != "" {
			h.Harness = &agentsession.Harness{Name: Harness, Version: l.Version}
		}
	}
	if created.IsZero() {
		// A transcript with no timestamp at all: the session format
		// needs one, and the epoch says it was not known.
		created = time.Unix(0, 0).UTC()
		cv.report.Addf(agentimport.Lossy, "claudecode/no-timestamp", file, 0, "the transcript has no timestamps; created_at is the epoch")
	}
	h.CreatedAt = created
	if h.Harness == nil {
		h.Harness = &agentsession.Harness{Name: Harness}
	}
	if t.agent == nil {
		cv.report.Identity(file, 0, "sessionId", "the header's id")
	} else {
		cv.report.Identity(file, 0, "agentId", "the header's "+agentimport.SourceMember+" native_id")
	}
	if h.CWD != "" {
		cv.report.Identity(file, 0, "cwd", "the header's cwd")
	}
	src := agentimport.Source{Format: Source}
	if cv.opts.Derive {
		src.Derived = agentimport.DeriveRules
	}
	if t.agent != nil {
		src.NativeID = t.agent.ID
	}
	if err := agentimport.SetSource(&h, src); err != nil {
		return h, err
	}
	cv.report.Addf(agentimport.Kept, "agentimport/provenance", file, 0,
		"the import is recorded in the header member %s", agentimport.SourceMember)
	if e, ok := firstEnvelope(tr); ok && (e.Entrypoint != "" || e.UserType != "") {
		env := map[string]string{}
		if e.Entrypoint != "" {
			env["entrypoint"] = e.Entrypoint
		}
		if e.UserType != "" {
			env["userType"] = e.UserType
		}
		raw, err := json.Marshal(env)
		if err != nil {
			return h, err
		}
		h.Extra[Source+":envelope"] = raw
	}
	if t.agent != nil && t.agent.Workflow != "" {
		// Kept under Slim too: it is what groups a run's agents.
		raw, err := json.Marshal(t.agent.Workflow)
		if err != nil {
			return h, err
		}
		h.Extra[Source+":workflow"] = raw
		cv.report.Addf(agentimport.Kept, "claudecode/workflow", file, 0, "the sub-agent's workflow run is the header member %s:workflow", Source)
	}
	if t.agent != nil && t.agent.Meta == nil && t.agent.MetaErr != nil {
		if json.Valid(t.agent.MetaRaw) && !cv.opts.Slim {
			raw, _, err := agentimport.CleanJSON(t.agent.MetaRaw)
			if err != nil {
				return h, err
			}
			h.Extra[Source+":agent_meta"] = raw
			cv.report.Addf(agentimport.Kept, "claudecode/agent-meta-undecodable", file, 0,
				"the sub-agent's meta file does not decode (%s); it is the header member %s:agent_meta, and the agent is linked as if it had none", agentimport.ErrorText(t.agent.MetaErr), Source)
		} else {
			cv.report.Addf(agentimport.Dropped, "claudecode/agent-meta-undecodable", file, 0,
				"the sub-agent's meta file does not decode (%s) and is left out", agentimport.ErrorText(t.agent.MetaErr))
		}
	}
	if t.agent != nil && t.agent.Meta != nil {
		if cv.opts.Slim {
			cv.report.Addf(agentimport.Dropped, "claudecode/agent-meta", file, 0, "the sub-agent's meta file (type, description, model) is left out")
		} else {
			raw, _, err := agentimport.CleanJSON(t.agent.Meta.Raw)
			if err != nil {
				return h, err
			}
			h.Extra[Source+":agent_meta"] = raw
			cv.report.Addf(agentimport.Kept, "claudecode/agent-meta", file, 0, "the sub-agent's meta file is the header member %s:agent_meta", Source)
		}
	}
	return h, nil
}
