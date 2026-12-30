package convert

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/claudecode"
	"github.com/ChristopherDavenport/agentsession"
)

// workflowTool is the tool whose call launches a workflow run.
const workflowTool = "Workflow"

// journalNS is the namespace of the custom entry a journal record is.
const journalNS = Source + ":journal"

// callRef is a tool call: its native ID and the agent whose transcript
// holds it, nil for the main one.
type callRef struct {
	owner *claudecode.Agent
	id    string
}

// workflowCall is a Workflow call, with every string of its input and of
// its result.
type workflowCall struct {
	callRef
	input, result []string
}

// journalRecord is a record of a workflow's journal placed in a session.
// stray says it is not the session's agent's own: it went to the parent.
type journalRecord struct {
	file  string
	rec   *claudecode.JournalRecord
	stray bool
}

// workflowSessionID derives a workflow agent's session ID from the
// session it came from and its place under it: one call launches many
// agents, so the call's ID cannot name them, and an agent keeps its ID
// whether or not the call is found.
func workflowSessionID(parent string, a *claudecode.Agent) string {
	return agentsession.SubsessionID(parent, "workflows/"+a.Workflow+"/agent-"+a.ID)
}

// workflowDir names a run's directory in the report, by its place: its
// name is a native identifier, as an agent's is.
func (cv *conversion) workflowDir(name string) string {
	return fmt.Sprintf("subagents/workflows/#%d", cv.workflowNo(name))
}

// workflowNo is a run's place among the session's, from 1; 0 for a name
// that is no run's.
func (cv *conversion) workflowNo(name string) int {
	return 1 + slices.IndexFunc(cv.session.Workflows, func(w *claudecode.Workflow) bool { return w.Name == name })
}

// matchWorkflows finds the call that launched each workflow agent: the
// one its meta file names, or else its run's.
func (cv *conversion) matchWorkflows() {
	cv.launchedBy = map[*claudecode.Agent]callRef{}
	if len(cv.session.Workflows) == 0 {
		return
	}
	uses, calls := cv.workflowCalls()
	for _, w := range cv.session.Workflows {
		run, inferred := matchRun(w.Name, calls, len(cv.session.Workflows))
		told := false
		for _, a := range cv.session.Agents {
			if a.Workflow != w.Name || a.Transcript == nil {
				continue
			}
			if a.Meta != nil && a.Meta.ToolUseID != "" {
				if ref, ok := uses[a.Meta.ToolUseID]; ok {
					cv.launchedBy[a] = ref
					continue
				}
				// It names a call the transcripts do not hold, so there
				// is another than the only one they do.
				if inferred {
					continue
				}
			}
			if run == nil {
				continue
			}
			cv.launchedBy[a] = run.callRef
			if inferred && !told {
				told = true
				cv.report.Addf(agentimport.Lossy, "claudecode/workflow-inferred", cv.workflowDir(w.Name), 0,
					"no result names the run; it is linked to the session's one Workflow call because there is no other call and no other run")
			}
		}
	}
}

// workflowCalls returns every tool call of the main transcript and of the
// agents directly under subagents/, by native ID, and the Workflow calls
// among them in the order read. A call a fork's transcript copies from
// its parent counts once.
func (cv *conversion) workflowCalls() (map[string]callRef, []*workflowCall) {
	uses := map[string]callRef{}
	byID := map[string]*workflowCall{}
	var calls []*workflowCall
	owners := []*claudecode.Agent{nil}
	for _, a := range cv.session.Agents {
		if a.Workflow == "" && a.Transcript != nil {
			owners = append(owners, a)
		}
	}
	lines := func(a *claudecode.Agent) []*claudecode.Line {
		if a == nil {
			return cv.session.Main.Lines
		}
		return a.Transcript.Lines
	}
	for _, a := range owners {
		for _, l := range lines(a) {
			if l.Err != nil || l.IsSynthetic() {
				continue
			}
			for _, b := range l.ToolUses() {
				if _, ok := uses[b.ID]; ok {
					continue
				}
				uses[b.ID] = callRef{a, b.ID}
				if b.Name == workflowTool {
					call := &workflowCall{callRef: uses[b.ID], input: stringsIn(b.Input)}
					byID[b.ID] = call
					calls = append(calls, call)
				}
			}
		}
	}
	for _, a := range owners {
		for _, l := range lines(a) {
			if l.Err != nil {
				continue
			}
			results := l.ToolResults()
			for _, r := range results {
				call := byID[r.ToolUseID]
				if call == nil || call.owner != a {
					continue
				}
				raw, err := json.Marshal(r)
				if err == nil {
					call.result = append(call.result, stringsIn(raw)...)
				}
				// The sidecar is the line's, so it says nothing of one
				// result among several.
				if len(results) == 1 {
					call.result = append(call.result, stringsIn(l.ToolUseResult)...)
				}
			}
		}
	}
	return uses, calls
}

// matchRun finds the call that launched the run named, among the
// session's Workflow calls, and says whether it is inferred from there
// being no other call and no other run. It returns nil rather than guess.
func matchRun(name string, calls []*workflowCall, runs int) (*workflowCall, bool) {
	var naming []*workflowCall
	if strings.HasPrefix(name, "wf_") {
		for _, c := range calls {
			if names(c.result, name) {
				naming = append(naming, c)
			}
		}
	}
	switch {
	case len(naming) == 1:
		return naming[0], false
	case len(naming) > 1:
		// The first launched the run when each later one resumes it,
		// naming it in its input, and the first does not.
		first := naming[0]
		if names(first.input, name) {
			return nil, false
		}
		for _, c := range naming[1:] {
			if c.owner != first.owner || !names(c.input, name) {
				return nil, false
			}
		}
		return first, false
	case len(calls) == 1 && runs == 1:
		return calls[0], true
	}
	return nil, false
}

// names reports whether one of the strings holds name whole, not as part
// of a longer one.
func names(in []string, name string) bool {
	part := func(s string, i int) bool {
		if i < 0 || i >= len(s) {
			return false
		}
		b := s[i]
		return b == '_' || b == '-' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
	}
	for _, s := range in {
		for from := 0; ; {
			i := strings.Index(s[from:], name)
			if i < 0 {
				break
			}
			i += from
			if !part(s, i-1) && !part(s, i+len(name)) {
				return true
			}
			from = i + 1
		}
	}
	return false
}

// stringsIn returns every string value in raw, at any depth.
func stringsIn(raw json.RawMessage) []string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			out = append(out, v)
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(v)
	return out
}

// linkWorkflows finds the workflow agents this transcript's calls
// launched.
func (c *converter) linkWorkflows() {
	c.launched = map[string][]*claudecode.Agent{}
	for _, a := range c.cv.session.Agents {
		if call, ok := c.cv.launchedBy[a]; ok && call.owner == c.t.agent {
			c.launched[call.id] = append(c.launched[call.id], a)
		}
	}
}

// workflowLinks writes a subsession link to each agent a call launched,
// so their cost counts in the caller's (RFC 0001, link). The run goes on
// after the call returns, and the output is the CLI's acknowledgement, so
// the links follow it and it names no leaf of theirs: a reader takes it
// for no agent's answer.
func (c *converter) workflowLinks(call *claudecode.Call, callID, tail string) (string, error) {
	agents := c.launched[call.Use.ID]
	delete(c.launched, call.Use.ID)
	ts := call.Line.Time()
	if call.Result != nil {
		ts = call.Result.Time()
	}
	for _, a := range agents {
		child := workflowSessionID(c.t.id, a)
		link := agentsession.NewSubsessionLink(child, callID)
		link.Timestamp = ts
		id, err := c.append(tail, link, nil)
		if err != nil {
			return "", err
		}
		tail = id
		c.spawned = append(c.spawned, spawn{agent: a, id: child, callID: callID, spawnedBy: callID})
	}
	return tail, nil
}

// placeJournals decides which session takes each journal record: its
// agent's, or for an agent with no transcript the one that launched the
// run, the main one when that is not known. It accounts for the lines
// that are no record.
func (cv *conversion) placeJournals() {
	cv.records = map[*claudecode.Agent][]journalRecord{}
	for _, w := range cv.session.Workflows {
		j := w.Journal
		if j == nil {
			continue
		}
		file := cv.workflowDir(w.Name) + "/journal.jsonl"
		for _, e := range j.Errors {
			cv.report.Line(agentimport.LineMalformed)
			cv.report.Addf(agentimport.Repaired, "claudecode/malformed-line", file, e.No, "skipped: %s", agentimport.ErrorText(e.Err))
		}
		for _, no := range j.NULLines {
			cv.report.Addf(agentimport.Repaired, "claudecode/nul-bytes", file, no, "NUL bytes removed from the line")
		}
		agents := map[string]*claudecode.Agent{}
		var parent *claudecode.Agent
		for _, a := range cv.session.Agents {
			if a.Workflow != w.Name || a.Transcript == nil {
				continue
			}
			agents[a.ID] = a
			if call, ok := cv.launchedBy[a]; ok {
				parent = call.owner
			}
		}
		for _, r := range j.Records {
			to, stray := agents[r.AgentID], false
			if to == nil {
				to, stray = parent, true
			}
			cv.records[to] = append(cv.records[to], journalRecord{file, r, stray})
		}
	}
}

// journal appends this session's journal records under tail, each a
// custom entry, and returns the last entry.
func (c *converter) journal(tail string) (string, error) {
	records := c.cv.records[c.t.agent]
	if tail == "" && len(records) > 0 {
		tail = c.b.Last()
	}
	for _, r := range records {
		if c.opts.Slim {
			c.report.Line(agentimport.LineDropped)
			c.report.Addf(agentimport.Dropped, "claudecode/workflow-journal", r.file, r.rec.No, "a workflow journal record is left out")
			continue
		}
		e := &agentsession.CustomEntry{NS: journalNS, Data: c.cleanAt(r.rec.Raw, r.file, r.rec.No)}
		id, err := c.b.Append(tail, e)
		if err != nil {
			return "", err
		}
		tail = id
		if r.rec.AgentID != "" {
			c.report.Identity(r.file, r.rec.No, "agentId", "a custom entry's data")
		}
		c.report.Line(agentimport.LineKept)
		c.report.Addf(agentimport.Kept, "claudecode/workflow-journal", r.file, r.rec.No, "a workflow journal record is a custom entry, ns %s", journalNS)
		if r.stray {
			c.report.Addf(agentimport.Lossy, "claudecode/journal-unplaced", r.file, r.rec.No,
				"the record's agent has no transcript in the run; it is on the parent's session")
		}
	}
	return tail, nil
}

// reason is why a file could not be read, without its path, which names
// the agent and the run.
func reason(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return agentimport.ErrorText(err)
}

// unread reports what under subagents/ was not read. An agent's and a
// run's names are left out of the paths.
func (cv *conversion) unread() {
	for _, u := range cv.session.Unread {
		parts := strings.Split(u.Path, "/")
		if len(parts) > 2 && parts[1] == "workflows" {
			switch run := parts[2]; {
			case cv.workflowNo(run) > 0:
				parts = append(strings.Split(cv.workflowDir(run), "/"), parts[3:]...)
			case strings.HasPrefix(run, "wf_"):
				// A file named for a run that is not listed as one.
				parts[2] = "wf_<id>" + path.Ext(run)
			}
		}
		for i, p := range parts {
			if strings.HasPrefix(p, "agent-") {
				ext := path.Ext(p)
				if strings.HasSuffix(p, ".meta.json") {
					ext = ".meta.json"
				}
				parts[i] = "agent-<id>" + ext
			}
		}
		name := strings.Join(parts, "/")
		if u.Err != nil {
			lost := ""
			if strings.HasSuffix(name, "/agent-<id>.jsonl") {
				lost = "; its agent is not converted and its usage is not counted"
			}
			cv.report.Addf(agentimport.Dropped, "claudecode/subagents-unreadable", name, 0,
				"%q could not be read: %s%s", name, reason(u.Err), lost)
			continue
		}
		count := fmt.Sprint(u.Files)
		if u.More {
			count += " or more"
		}
		cv.report.Addf(agentimport.Dropped, "claudecode/subagents-unread", name, 0, "%q is not read (files: %s)", name, count)
	}
	if n := cv.session.MoreUnread; n > 0 {
		cv.report.Addf(agentimport.Dropped, "claudecode/subagents-unread", "subagents", 0,
			"%d more paths under subagents/ are not read", n)
	}
}
