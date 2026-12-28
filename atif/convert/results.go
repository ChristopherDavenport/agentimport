package convert

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/atif"
	"github.com/ChristopherDavenport/agentsession"
	"github.com/ChristopherDavenport/openresponses"
)

// results converts a step's observation results, in order: a result
// naming a call is its output, preceded by the link to a sub-agent it
// references; a result naming no call is a user message, after the
// outputs, with links to the sub-agents it references. local holds the
// step's calls by native id and order in the order they were made.
func (c *docConv) results(i int, s *atif.Step, local map[string][]*call, order []*call) ([]agentsession.Entry, error) {
	o := s.Observation
	if o == nil {
		return nil, nil
	}
	line := i + 1
	if o.Err != nil {
		// stepRest keeps it.
		return nil, nil
	}
	// mini-swe-agent's chat shape: no result of a step names a call, the
	// tool messages first, one per call, then the environment's user
	// messages (mini_swe_agent.py, _add_observation_to_last_agent_step).
	paired := len(order) > 0 && len(o.Results) >= len(order)
	for _, r := range o.Results {
		if r == nil || r.Err != nil || r.SourceCallID != "" {
			paired = false
		}
	}
	switch {
	case paired && len(o.Results) == len(order):
		c.addf(agentimport.Repaired, "atif/result-paired-by-order", line,
			"none of the step's %d results names its call; they are its %d calls' outputs, in order", len(o.Results), len(order))
	case paired:
		c.addf(agentimport.Repaired, "atif/result-paired-by-order", line,
			"none of the step's %d results names its call; the first %d are its %d calls' outputs, in order, and the rest user messages after them, as mini-swe-agent's environment messages are", len(o.Results), len(order), len(order))
	}
	var outputs, after []agentsession.Entry
	for j, r := range o.Results {
		if r == nil || r.Err != nil {
			c.addf(agentimport.Dropped, "atif/result-malformed", line, "result %d is not an object and is left out", j)
			continue
		}
		var cl *call
		switch {
		case paired && j < len(order):
			cl = order[j]
		case r.SourceCallID != "":
			cl = c.findCall(r.SourceCallID, i, local)
		}
		switch {
		case cl != nil && !cl.answered:
			ents, err := c.output(i, s, r, cl)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, ents...)
		case cl != nil:
			e, err := c.resultCustom(i, r, cl.id)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, e)
			c.addf(agentimport.Kept, "atif/duplicate-result", line,
				"a second result for tool call %s, which an output already answers, is a custom entry", r.SourceCallID)
		default:
			ents, err := c.calllessResult(i, s, r)
			if err != nil {
				return nil, err
			}
			after = append(after, ents...)
		}
	}
	out := append(outputs, after...)
	if err := c.observationRest(i, o, out); err != nil {
		return nil, err
	}
	return out, nil
}

// observationRest keeps an observation's members the conversion does
// not map on the last entry made from its results.
func (c *docConv) observationRest(i int, o *atif.Observation, out []agentsession.Entry) error {
	if len(o.Members.Extra) == 0 {
		return nil
	}
	if len(out) == 0 {
		keys := slices.Sorted(maps.Keys(o.Members.Extra))
		c.addf(agentimport.Dropped, "atif/unknown-member", i+1, "an observation with nothing converted carries members, which are left out: %s", strings.Join(keys, ", "))
		return nil
	}
	c.reportMembers(i+1, "observation", o.Members.Extra, o.Mistyped())
	if c.fam.opts.Slim {
		return nil
	}
	return c.b.Member(out[len(out)-1], "observation", o.Members.Extra)
}

// findCall finds the call a result names: one of its own step's, the
// first not yet answered, or, as Harbor's validator would refuse, one
// of an earlier step's, the latest with that id.
func (c *docConv) findCall(native string, i int, local map[string][]*call) *call {
	if q := local[native]; len(q) > 0 {
		for _, cl := range q {
			if !cl.answered {
				return cl
			}
		}
		return q[len(q)-1]
	}
	var found *call
	for _, cl := range c.calls {
		if cl.native == native && cl.step < i && (found == nil || !cl.answered || found.answered) {
			found = cl
		}
	}
	if found != nil && !found.answered {
		c.addf(agentimport.Repaired, "atif/result-foreign-call", i+1,
			"a result names tool call %s of step %d rather than one of its own step's, which Harbor's validator refuses; it is that call's output", native, found.step+1)
	}
	return found
}

// output converts a call's result into its output, preceded by the link
// to the sub-agent its first resolvable reference names, whose leaf the
// output then names.
func (c *docConv) output(i int, s *atif.Step, r *atif.Result, cl *call) ([]agentsession.Entry, error) {
	line := i + 1
	cl.answered = true
	out := &openresponses.FunctionCallOutput{CallID: cl.id}
	switch {
	case c.rawToolResult(i, r, &out.Output):
	case r.Content.Parts != nil:
		out.Output.Parts = c.inputParts(i, r.Content)
	default:
		out.Output.Text = r.Content.Text
	}
	e := agentsession.NewItemEntry(out)
	if cl.custom {
		if err := c.b.Member(e, "tool_kind", "custom"); err != nil {
			return nil, err
		}
	}
	var entries, after []agentsession.Entry
	linked := false
	if rec, ok := c.spawnedBy[cl.native]; ok && !c.sidechains[rec.agent].done {
		ts := c.stepTime(i, s)
		if ts.IsZero() {
			ts = c.last
		}
		child, leaf, ok := c.sidechainChild(c.sidechains[rec.agent], cl.id, !rec.waited, ts)
		switch {
		case ok && rec.waited:
			linked = true
			entries = append(entries, agentsession.NewSubsessionLink(child, cl.id))
			if leaf != "" {
				e.Parents = []agentsession.EntryRef{{Session: child, Entry: leaf}}
			}
		case ok:
			// The output is the CLI's acknowledgement that the agent
			// started; the peer link follows it (RFC 0001, link).
			link := agentsession.NewLinkEntry(agentsession.RelPeer, child)
			link.CallID = cl.id
			after = append(after, link)
		}
	}
	// Every sub-agent the call's result names is the call's: each is a
	// subsession linked by its call_id before the output, which names
	// each child's leaf (RFC 0001, link). The first child's ID derives
	// from the call's; spawn gives a later one its own.
	for _, ref := range r.Refs.List {
		child, leaf, ok, err := c.spawn(i, s, ref, cl.id, "")
		if err != nil {
			return nil, err
		}
		if !ok {
			if err := c.keepRef(e, i, ref); err != nil {
				return nil, err
			}
			continue
		}
		if linked {
			c.addf(agentimport.Lossy, "atif/subagent-shared-call", line,
				"call %s's result names more than one sub-agent; session %s is another subsession of the call, linked by its call_id, and its ID is not derived from the call's, which the first child holds", cl.id, child)
		}
		linked = true
		link := agentsession.NewSubsessionLink(child, cl.id)
		if err := c.refMembers(link, i, ref); err != nil {
			return nil, err
		}
		entries = append(entries, link)
		if leaf != "" {
			e.Parents = append(e.Parents, agentsession.EntryRef{Session: child, Entry: leaf})
		}
	}
	if err := c.resultMembers(e, i, r); err != nil {
		return nil, err
	}
	if r.Refs.Object {
		c.addf(agentimport.Repaired, "atif/ref-object", line, "subagent_trajectory_ref is one object, as RFC 0001 v1.0 wrote it, not a list; it is read as a list of one")
	}
	return append(append(entries, e), after...), nil
}

// rawToolResult takes the block a Claude Code run recorded as what the
// model saw, which Harbor's own resume prefers: its adapter appends the
// tool's stdout and metadata to the result's content.
func (c *docConv) rawToolResult(i int, r *atif.Result, out *openresponses.FunctionCallOutputData) bool {
	if a := c.t.Agent; a == nil || a.Err != nil || a.Name != "claude-code" {
		return false
	}
	raw := object(object(object(r.Ext)["tool_result_metadata"])["raw_tool_result"])
	content, ok := raw["content"]
	if !ok {
		return false
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		out.Text = text
	} else {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(content, &blocks) != nil {
			return false
		}
		parts := openresponses.Contents{}
		for _, b := range blocks {
			if b.Type != "text" {
				return false
			}
			parts = append(parts, &openresponses.InputText{Text: b.Text})
		}
		out.Parts = parts
	}
	c.addf(agentimport.Repaired, "atif/raw-tool-result", i+1,
		"the result's content is Claude Code's block with the tool's stdout and metadata appended; the output is the block the model saw, from extra.tool_result_metadata.raw_tool_result")
	return true
}

// resultMembers keeps a result's extra and the members the conversion
// does not map on the entry made from it.
func (c *docConv) resultMembers(e agentsession.Entry, i int, r *atif.Result) error {
	if err := c.keepExtra(e, i, r.Ext); err != nil {
		return err
	}
	return c.resultRest(e, i, r)
}

// resultRest keeps a result's members the conversion does not map,
// undeclared ones and declared ones of another JSON type, on the entry
// made from it.
func (c *docConv) resultRest(e agentsession.Entry, i int, r *atif.Result) error {
	rest := map[string]json.RawMessage{}
	for k, v := range r.Members.Extra {
		rest[k] = v
	}
	mistyped := r.Mistyped()
	if r.Content.Raw != nil {
		rest["content"] = r.Content.Raw
		mistyped = append(mistyped, "content")
	}
	if r.Refs.Raw != nil {
		rest["subagent_trajectory_ref"] = r.Refs.Raw
		mistyped = append(mistyped, "subagent_trajectory_ref")
	}
	if len(rest) == 0 {
		return nil
	}
	c.reportMembers(i+1, "result", rest, mistyped)
	if c.fam.opts.Slim {
		return nil
	}
	return c.b.Member(e, "result", rest)
}

// resultCustom keeps a result as a custom entry.
func (c *docConv) resultCustom(i int, r *atif.Result, callID string) (agentsession.Entry, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if raw, err = c.clean(i+1, raw); err != nil {
		return nil, err
	}
	data, err := json.Marshal(map[string]json.RawMessage{"result": raw})
	if err != nil {
		return nil, err
	}
	e := &agentsession.CustomEntry{NS: Source, Data: data, CallID: callID}
	return e, nil
}

// calllessResult converts a result that names no call of the document:
// links to the sub-agents it references, then its content as a user
// message, which is what Harbor's own export sends the model.
func (c *docConv) calllessResult(i int, s *atif.Step, r *atif.Result) ([]agentsession.Entry, error) {
	line := i + 1
	entries, leaves, err := c.calllessRefs(i, s, r)
	if err != nil {
		return nil, err
	}
	if hasContent(r.Content) {
		e := agentsession.NewItemEntry(openresponses.UserMessage(c.inputParts(i, r.Content)...))
		// The content is what the children it references sent back.
		e.Parents = leaves
		if err := c.resultMembers(e, i, r); err != nil {
			return nil, err
		}
		entries = append(entries, e)
		if r.SourceCallID != "" {
			if err := c.b.Member(e, "source_call_id", r.SourceCallID); err != nil {
				return nil, err
			}
			c.addf(agentimport.Lossy, "atif/result-unknown-call", line,
				"a result names tool call %s, which no step of the document made; it is a user message, the id in %s:source_call_id", r.SourceCallID, Source)
		} else {
			c.addf(agentimport.Lossy, "atif/result-without-call", line,
				"a result that names no tool call is a user message after the step's outputs, as Harbor's own export sends it")
		}
	} else if len(entries) == 0 {
		c.addf(agentimport.Dropped, "atif/result-empty", line, "a result with no content, no call and no sub-agent is left out")
	} else if len(r.Members.Extra) > 0 || !atif.IsNull(r.Ext) {
		if err := c.resultMembers(entries[len(entries)-1], i, r); err != nil {
			return nil, err
		}
	}
	return entries, nil
}

// calllessRefs links the sub-agents a result references with no call,
// and returns the links and the children's leaves, which the entry that
// takes their work in names in parents (RFC 0001, link).
func (c *docConv) calllessRefs(i int, s *atif.Step, r *atif.Result) ([]agentsession.Entry, []agentsession.EntryRef, error) {
	var out []agentsession.Entry
	var leaves []agentsession.EntryRef
	for _, ref := range r.Refs.List {
		ents, leaf, err := c.calllessRef(i, s, ref)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, ents...)
		if leaf.Entry != "" {
			leaves = append(leaves, leaf)
		}
	}
	if r.Refs.Object && len(r.Refs.List) > 0 {
		c.addf(agentimport.Repaired, "atif/ref-object", i+1, "subagent_trajectory_ref is one object, as RFC 0001 v1.0 wrote it, not a list; it is read as a list of one")
	}
	return out, leaves, nil
}

// calllessRef converts the sub-agent a reference with no call names,
// and returns the link to it: a child the host started (RFC 0001 0.19,
// link), whose subsession link carries a spawn_id the conversion
// chooses, since the document records none. A reference spawn could
// not convert is a custom entry.
func (c *docConv) calllessRef(i int, s *atif.Step, ref *atif.Ref) ([]agentsession.Entry, agentsession.EntryRef, error) {
	var none agentsession.EntryRef
	spawnID := c.spawnID(c.line(i + 1))
	child, leaf, ok, err := c.spawn(i, s, ref, "", spawnID)
	if err != nil {
		return nil, none, err
	}
	if !ok {
		raw, err := json.Marshal(ref)
		if err != nil {
			return nil, none, err
		}
		if raw, err = c.clean(i+1, raw); err != nil {
			return nil, none, err
		}
		data, err := json.Marshal(map[string]json.RawMessage{"subagent_trajectory_ref": raw})
		if err != nil {
			return nil, none, err
		}
		return []agentsession.Entry{&agentsession.CustomEntry{NS: Source, Data: data}}, none, nil
	}
	c.spawnIDs[spawnID] = true
	link := agentsession.NewSpawnLink(child, spawnID)
	if err := c.refMembers(link, i, ref); err != nil {
		return nil, none, err
	}
	c.addf(agentimport.Lossy, "atif/callless-subagent", i+1,
		"a sub-agent no tool call spawned (a harness's helper, such as a summariser) is a child the host started, session %s, linked by spawn_id %s, which the conversion chose: the document names none", child, spawnID)
	var at agentsession.EntryRef
	if leaf != "" {
		at = agentsession.EntryRef{Session: child, Entry: leaf}
	}
	return []agentsession.Entry{link}, at, nil
}

// hostSpawns writes the links to the children the host started that a
// step of agentsession's exporter carries under
// extra.agentsession.subsessions (RFC 0001, Projections/ATIF, 0.19):
// each link came before the entry the step was built from, so it is
// written before the step, by the spawn_id the record names. The
// records are taken out of the step's extra, which is kept as before.
func (c *docConv) hostSpawns(i int, s *atif.Step) error {
	ext := object(s.Ext)
	as := object(ext["agentsession"])
	raw, ok := as["subsessions"]
	if !ok {
		return nil
	}
	var recs []json.RawMessage
	if json.Unmarshal(raw, &recs) != nil {
		// Not a list: the extra keeps it as written.
		return nil
	}
	for _, rec := range recs {
		e, err := c.hostSpawn(i, s, rec)
		if err != nil {
			return err
		}
		if _, err := c.appendEntry(e); err != nil {
			return err
		}
	}
	delete(as, "subsessions")
	data, err := json.Marshal(as)
	if err != nil {
		return err
	}
	ext["agentsession"] = data
	if s.Ext, err = json.Marshal(ext); err != nil {
		return err
	}
	return nil
}

// hostSpawn converts one subsessions record: the child its
// subagent_trajectory_ref names, linked by the record's spawn_id, or by
// one the conversion chooses when the record's is not one the format
// takes or another link of the session carries it. A record whose child
// cannot be converted is a custom entry.
func (c *docConv) hostSpawn(i int, s *atif.Step, rec json.RawMessage) (agentsession.Entry, error) {
	keep := func() (agentsession.Entry, error) {
		raw, err := c.clean(i+1, rec)
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(map[string]json.RawMessage{"subsession": raw})
		if err != nil {
			return nil, err
		}
		c.addf(agentimport.Dropped, "atif/host-spawn-unresolved", i+1,
			"a child the host started, carried under extra.agentsession.subsessions, names no trajectory this conversion can read; the record is a custom entry")
		return &agentsession.CustomEntry{NS: Source, Data: data}, nil
	}
	fields := object(rec)
	var ref *atif.Ref
	if raw, ok := fields["subagent_trajectory_ref"]; ok {
		if json.Unmarshal(raw, &ref) != nil {
			ref = nil
		}
	}
	if ref == nil {
		return keep()
	}
	spawnID := str(fields["spawn_id"])
	chosen := !spawnIDForm(spawnID) || c.spawnIDs[spawnID]
	if chosen {
		spawnID = c.spawnID(c.line(i + 1))
	}
	child, _, ok, err := c.spawn(i, s, ref, "", spawnID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return keep()
	}
	c.spawnIDs[spawnID] = true
	link := agentsession.NewSpawnLink(child, spawnID)
	link.URL, link.Task, link.Context = str(fields["url"]), str(fields["task"]), str(fields["context"])
	if err := c.refMembers(link, i, ref); err != nil {
		return nil, err
	}
	rest := map[string]json.RawMessage{}
	for k, v := range fields {
		switch k {
		case "spawn_id", "subagent_trajectory_ref", "url", "task", "context":
		default:
			rest[k] = v
		}
	}
	if len(rest) > 0 && !c.fam.opts.Slim {
		if err := c.b.Member(link, "subsession", rest); err != nil {
			return nil, err
		}
	}
	if chosen {
		c.addf(agentimport.Lossy, "atif/host-spawn", i+1,
			"a child the host started, carried under extra.agentsession.subsessions, is session %s, linked by spawn_id %s, which the conversion chose: the record's is missing, not one the format takes, or another link's", child, spawnID)
	} else {
		c.addf(agentimport.Lossy, "atif/host-spawn", i+1,
			"a child the host started, carried under extra.agentsession.subsessions, is session %s, linked by the record's spawn_id %s in a new link entry; the record's entry_id and session are %s:subsession", child, spawnID, Source)
	}
	return link, nil
}

// spawnIDForm reports whether id is a spawn_id in the form RFC 0001
// takes: a non-empty string of ASCII letters, digits, '_' and '-'.
func spawnIDForm(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

// spawnID is the spawn_id for a child the host started at the line
// given, the step's place in the document as findings name it, also in
// a Claude Code sub-agent's session made from interleaved steps:
// step-<line>, and -2, -3 and so on after it for a second and
// later child of the same step, so no two links of the session carry
// one, as RFC 0001 requires.
func (c *docConv) spawnID(line int) string {
	id := fmt.Sprintf("step-%d", line)
	for n := 2; c.spawnIDs[id]; n++ {
		id = fmt.Sprintf("step-%d-%d", line, n)
	}
	return id
}

// refMembers keeps what a reference holds beside the link made from it.
func (c *docConv) refMembers(link *agentsession.LinkEntry, i int, ref *atif.Ref) error {
	if c.exporter {
		c.native[link] = str(object(ref.Ext)["entry_id"])
	}
	if err := c.keepExtra(link, i, ref.Ext); err != nil {
		return err
	}
	if ref.SessionID != "" {
		if err := c.b.Member(link, "session_id", ref.SessionID); err != nil {
			return err
		}
	}
	if len(ref.Members.Extra) > 0 {
		c.reportMembers(i+1, "ref", ref.Members.Extra, ref.Mistyped())
		if !c.fam.opts.Slim {
			return c.b.Member(link, "ref", ref.Members.Extra)
		}
	}
	return nil
}

// keepRef keeps an unresolved reference on the output it was on.
func (c *docConv) keepRef(e agentsession.Entry, i int, ref *atif.Ref) error {
	raw, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	base := e.Base()
	var refs []json.RawMessage
	if prev, ok := base.Unknown[Source+":refs"]; ok {
		_ = json.Unmarshal(prev, &refs)
	}
	return c.b.Member(e, "refs", append(refs, raw))
}

// spawn resolves a reference to an embedded trajectory or a file and
// converts it into a session of its own, after this one: a subsession
// of callID, or, with none, a child the host started, linked by
// spawnID. It returns the child's session ID and leaf, or ok false
// with the reason reported.
func (c *docConv) spawn(i int, s *atif.Step, ref *atif.Ref, callID, spawnID string) (child, leaf string, ok bool, err error) {
	line := i + 1
	if ref == nil || ref.Err != nil {
		c.addf(agentimport.Dropped, "atif/ref-unresolved", line, "a sub-agent reference that is not an object resolves nothing")
		return "", "", false, nil
	}
	var (
		in  docInput
		key string
		emb *atif.Trajectory
	)
	switch {
	case ref.TrajectoryID != "" && c.byTID[ref.TrajectoryID] != nil:
		emb = c.byTID[ref.TrajectoryID]
		if c.fam.embedded[emb] {
			c.repeated(line, "embedded trajectory "+ref.TrajectoryID)
			return "", "", false, nil
		}
		in = docInput{t: emb, name: c.in.name + "#" + ref.TrajectoryID, dir: c.in.dir}
		key = "trajectory/" + ref.TrajectoryID
	case ref.TrajectoryPath != "":
		real, rerr := c.fam.resolve(c.in.dir, ref.TrajectoryPath)
		if rerr == nil && c.fam.done[real] {
			c.repeated(line, c.fam.display(real))
			return "", "", false, nil
		}
		var f *atif.File
		if rerr == nil {
			f, rerr = c.fam.readDoc(real)
		}
		if rerr != nil {
			c.addf(agentimport.Dropped, "atif/ref-unresolved", line,
				"sub-agent file %s cannot be read (%s); the reference is kept and no session is made for it", ref.TrajectoryPath, agentimport.ErrorText(rerr))
			return "", "", false, nil
		}
		c.fam.take(real)
		in = docInput{t: f.Doc, file: f, name: c.fam.display(real), dir: filepath.Dir(real), real: real}
		key = "file/" + c.fam.display(real)
	default:
		what := "names neither an embedded trajectory of this document nor a file"
		if ref.TrajectoryID != "" {
			what = fmt.Sprintf("names trajectory %s, which this document does not embed", ref.TrajectoryID)
		}
		c.addf(agentimport.Dropped, "atif/ref-unresolved", line, "a sub-agent reference %s; it is kept and no session is made for it", what)
		return "", "", false, nil
	}
	if emb != nil {
		c.fam.embedded[emb] = true
	}
	t := target{parent: c.tgt.id, spawnedBy: callID, native: in.t.SessionID, created: c.stepTime(i, s)}
	if t.created.IsZero() {
		t.created = c.last
	}
	switch {
	case callID != "" && !c.fam.ids[agentsession.SubsessionID(c.tgt.id, callID)]:
		t.id = agentsession.SubsessionID(c.tgt.id, callID)
		c.fam.ids[t.id] = true
	case callID != "":
		// Another child of the call holds the ID derived from it; this
		// one keeps its own, as a child no call names does.
		t.id, t.derived = c.fam.claim(in.t.SessionID, c.tgt.id, key)
	case spawnID != "":
		t.id, t.spawnedBy = agentsession.SpawnedSessionID(c.tgt.id, spawnID), spawnID
		c.fam.ids[t.id] = true
	default:
		t.id, t.derived = c.fam.claim(in.t.SessionID, c.tgt.id, key)
	}
	sessions, leaf, cerr := c.fam.child(in, t, c.report, c.in.name)
	if cerr != nil {
		return "", "", false, nil
	}
	c.children = append(c.children, sessions...)
	return t.id, leaf, true, nil
}

// repeated reports a reference to a document the conversion already
// converted: itself, an ancestor, or another reference's.
func (c *docConv) repeated(line int, what string) {
	c.addf(agentimport.Lossy, "atif/ref-repeated", line,
		"a sub-agent reference names %s, which this conversion already converted (another reference's, an ancestor, or itself); it is not converted again or linked, and the reference is kept", what)
}

// child converts a sub-agent's or continuation's document into its
// sessions, its findings and units in report. A document that fails to
// convert is a finding, and its units are dropped.
func (fam *family) child(in docInput, t target, report *agentimport.Report, from string) ([]*agentsession.Session, string, error) {
	units := in.t.Units()
	if in.file != nil && in.file.CutStep {
		units++
	}
	if in.synthetic {
		// Its root is the other document's.
		units--
	}
	drop := func(units int) {
		for range units {
			report.Line(agentimport.LineDropped)
		}
	}
	// Each file and embedded trajectory converts once, so neither can
	// nest without end; this bound holds whatever names a document.
	key := in.key()
	if fam.depth >= maxDepth || fam.active[key] {
		drop(units)
		why := fmt.Sprintf("nests %d documents deep, past the %d the conversion follows", fam.depth+1, maxDepth)
		if fam.active[key] {
			why = "is one the conversion is converting already, which names itself through it"
		}
		report.Addf(agentimport.Dropped, "atif/subagent-nesting", in.name, 0,
			"the document named from %s %s; its %d units are left out", displayName(from), why, units)
		return nil, "", errNesting
	}
	fam.active[key] = true
	fam.depth++
	defer func() {
		delete(fam.active, key)
		fam.depth--
	}()
	sub := agentimport.NewReport(Source)
	sub.Unit = Unit
	taken, held := len(fam.taken), len(fam.held)
	sessions, leaf, err := fam.one(in, t, sub)
	if err == nil && in.real != "" {
		fam.held = append(fam.held, in.real)
	}
	if err != nil {
		// The files the document named went with it: their sessions
		// are not returned and their units are in sub, which is not
		// merged.
		fam.held = fam.held[:held]
		for _, p := range fam.taken[taken:] {
			if f := fam.files[p]; f != nil {
				units += f.Units()
			}
		}
		drop(units)
		report.Addf(agentimport.Dropped, "atif/subagent-failed", in.name, 0,
			"the document named from %s could not be converted (%s); its %d units are left out", displayName(from), agentimport.ErrorText(err), units)
		return nil, "", err
	}
	report.Merge(sub)
	return sessions, leaf, nil
}

// maxDepth is how deep the conversion follows sub-agents and
// continuations below the main document.
const maxDepth = 32

// errNesting is why a document past maxDepth, or one already being
// converted, is not.
var errNesting = errors.New("nested too deep, or a cycle")

// key identifies a document while it converts: its trajectory, and for
// a sub-agent's interleaved steps, the first of them and the agent.
func (in docInput) key() string {
	if in.synthetic && len(in.t.Steps) > 0 {
		return fmt.Sprintf("steps:%p:%s", in.t.Steps[0], in.name)
	}
	return fmt.Sprintf("doc:%p", in.t)
}

// unlinked converts the trajectories this one embeds that no reference
// named, as sessions with parent_session alone.
func (c *docConv) unlinked() error {
	for n, sub := range c.t.Subagents {
		if sub == nil || sub.Err != nil {
			c.report.Line(agentimport.LineMalformed)
			c.addf(agentimport.Repaired, "atif/subagent-malformed", 0, "embedded trajectory %d is not an object and is skipped", n)
			continue
		}
		if c.fam.embedded[sub] {
			continue
		}
		c.fam.embedded[sub] = true
		name := sub.TrajectoryID
		if name == "" || c.byTID[name] != sub {
			name = fmt.Sprint(n)
		}
		t := target{parent: c.tgt.id, native: sub.SessionID, created: c.last}
		t.id, t.derived = c.fam.claim(sub.SessionID, c.tgt.id, "trajectory/"+name)
		in := docInput{t: sub, name: c.in.name + "#" + name, dir: c.in.dir}
		c.addf(agentimport.Lossy, "atif/subagent-unlinked", 0,
			"embedded trajectory %s is referenced by no step; it is session %s with parent_session alone", name, t.id)
		sessions, _, err := c.fam.child(in, t, c.report, c.in.name)
		if err != nil {
			continue
		}
		c.children = append(c.children, sessions...)
	}
	return nil
}

// continuation converts the document this one continues in, ATIF's
// continued_trajectory_ref, as the session this one is continued in:
// this one ends with a continued_in link, and the successor names it in
// parent_session.
func (c *docConv) continuation() error {
	ref := c.t.ContinuedRef
	if ref == "" {
		return nil
	}
	real, err := c.fam.resolve(c.in.dir, ref)
	if err == nil && c.fam.done[real] {
		c.addf(agentimport.Repaired, "atif/continuation-repeated", 0,
			"the continuation %s is a document this conversion already converted (itself or one before it); the chain ends here", ref)
		return nil
	}
	var f *atif.File
	if err == nil {
		f, err = c.fam.readDoc(real)
	}
	if err != nil {
		c.addf(agentimport.Dropped, "atif/continuation-missing", 0,
			"the continuation %s cannot be read (%s); it is the header member %s:continued_trajectory_ref", ref, agentimport.ErrorText(err), Source)
		return nil
	}
	c.fam.take(real)
	name := c.fam.display(real)
	seed := c.settings
	if c.tail != "" {
		if ctx, err := c.b.S.ContextAt(c.tail); err == nil {
			seed = ctx.Settings
		}
	}
	t := target{parent: c.tgt.id, native: f.Doc.SessionID, created: c.last, seed: &seed}
	t.id, t.derived = c.fam.claim(f.Doc.SessionID, c.tgt.id, "continuation/"+name)
	sessions, _, err := c.fam.child(docInput{t: f.Doc, file: f, name: name, dir: filepath.Dir(real), real: real}, t, c.report, c.in.name)
	if err != nil {
		return nil
	}
	if _, err := c.appendEntry(agentsession.NewLinkEntry(agentsession.RelContinuedIn, t.id)); err != nil {
		return err
	}
	c.after = append(c.after, sessions...)
	return nil
}
