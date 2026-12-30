package convert

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/claudecode"
	"github.com/ChristopherDavenport/agentsession"
	"github.com/ChristopherDavenport/openresponses"
)

// converter converts one transcript into one session.
type converter struct {
	cv     *conversion
	opts   Options
	report *agentimport.Report
	file   string
	tr     *claudecode.Transcript
	tree   *claudecode.Tree
	b      *agentimport.Builder
	t      target

	disp map[*claudecode.Line]agentimport.Disposition
	// calls maps a native tool_use ID to the call ID recorded for it,
	// and callEntries to the entry holding the call: the latest call
	// with the ID.
	calls       map[string]string
	callEntries map[string]string
	// ends maps a native uuid to the last entry of the unit the line is
	// in: where the conversation was once the line was written. The
	// builder's own map holds the first entry made from each line.
	ends map[string]string
	// agents maps a native tool_use ID to the agent the call spawned.
	agents map[string]*claudecode.Agent
	// launched maps a native tool_use ID to the workflow agents the call
	// launched.
	launched map[string][]*claudecode.Agent
	// spawned lists the agents this transcript's calls linked, in the
	// order the links were written.
	spawned []spawn
	// echoWire is what the transcript's first prompt snapshot says of
	// echoing the model's arguments, for the part of a path before any
	// snapshot.
	echoWire bool
	// envelope is what every line of the transcript is expected to say
	// of the members the header and the file's kind already record.
	envelope expected
	// copied holds the message IDs of the parent's responses, for a
	// fork, whose transcript opens with a copy of one.
	copied map[string]bool
	// skills maps a Skill call's result line uuid, and its native
	// tool_use ID, to the call, for the skill's body that follows it.
	skills map[string]skillCall
}

// skillCall is a Skill tool call whose output the conversion wrote.
type skillCall struct {
	callID, name string
}

// expected is the envelope a transcript's lines share.
type expected struct {
	sessionID  string
	agentID    string
	sidechain  bool
	entrypoint string
	userType   string
}

// spawn is an agent a call of this transcript linked. spawnedBy is set
// for a subsession's header. A synchronous
// one is converted when its link is written, so the call's output can
// name its leaf; sessions holds what that made.
type spawn struct {
	agent     *claudecode.Agent
	id        string
	callID    string
	spawnedBy string
	sessions  []*agentsession.Session
}

// pathState is what is in force at a point of the tree, along the path
// from its root. Its maps are replaced, never changed in place, so a
// branch shares its trunk's.
type pathState struct {
	model   string
	cwd     string
	branch  string
	version string
	// tools are the tool definitions a config entry put in force, by
	// name, as encoded.
	tools map[string]string
	// echo is what the last prompt snapshot on the path says of
	// echoing the model's arguments; nil before the first.
	echo *bool
	// side holds, per side record type, the value last written on the
	// path, so an unchanged repeat is not written again.
	side map[string]string
}

func newConverter(cv *conversion, tr *claudecode.Transcript, file string, t target, b *agentimport.Builder) *converter {
	c := &converter{
		cv: cv, opts: cv.opts, report: cv.report, file: file, tr: tr, b: b, t: t,
		disp:        map[*claudecode.Line]agentimport.Disposition{},
		calls:       map[string]string{},
		callEntries: map[string]string{},
		ends:        map[string]string{},
		agents:      map[string]*claudecode.Agent{},
	}
	c.tree = claudecode.BuildTree(tr)
	for _, l := range tr.Lines {
		if snap, ok := l.PromptSnapshot(); ok {
			c.echoWire = snap.EchoWireToolInputs
			break
		}
	}
	c.envelope = expected{sessionID: cv.session.ID, sidechain: t.agent != nil}
	if t.agent != nil {
		c.envelope.agentID = t.agent.ID
	}
	if e, ok := firstEnvelope(tr); ok {
		c.envelope.entrypoint, c.envelope.userType = e.Entrypoint, e.UserType
	}
	if t.agent != nil && t.parentTr != nil && isFork(t.agent, tr) {
		c.copied = map[string]bool{}
		for _, l := range t.parentTr.Lines {
			if l.Err == nil && l.Type == claudecode.TypeAssistant && l.Message != nil && l.Message.ID != "" {
				c.copied[l.Message.ID] = true
			}
		}
	}
	c.linkAgents()
	c.linkWorkflows()
	return c
}

// firstEnvelope returns the first tree line, whose entrypoint and
// userType the header records.
func firstEnvelope(tr *claudecode.Transcript) (*claudecode.Line, bool) {
	for _, l := range tr.Lines {
		if l.Err == nil && l.InTree() {
			return l, true
		}
	}
	return nil, false
}

// isFork reports whether an agent is a fork: its meta file says so, or
// its transcript opens with a fork-context-ref.
func isFork(a *claudecode.Agent, tr *claudecode.Transcript) bool {
	if a.Meta != nil && a.Meta.IsFork {
		return true
	}
	for _, l := range tr.Lines {
		if l.Type == claudecode.TypeForkContextRef {
			return true
		}
	}
	return false
}

func (c *converter) addf(kind agentimport.Kind, code string, l *claudecode.Line, format string, args ...any) {
	line := 0
	if l != nil {
		line = l.No
	}
	c.report.Addf(kind, code, c.file, line, format, args...)
}

// mark records where a line ended up; the first mark stands.
func (c *converter) mark(l *claudecode.Line, d agentimport.Disposition) {
	if _, ok := c.disp[l]; !ok {
		c.disp[l] = d
	}
}

// bind records the first entry made from a native line.
func (c *converter) bind(l *claudecode.Line, id string) {
	if l.UUID == "" {
		return
	}
	if _, ok := c.b.ID(l.UUID); !ok {
		c.b.Bind(l.UUID, id)
	}
}

// run walks the tree from each root, then names the leaf and tallies
// every line.
func (c *converter) run() error {
	t := c.tree
	for _, l := range t.Dangling {
		c.addf(agentimport.Repaired, "claudecode/dangling-parent", l, "parent %s is not in the transcript; the line starts a root", l.ParentUUID)
	}
	for _, l := range t.Cycles {
		c.addf(agentimport.Repaired, "claudecode/parent-cycle", l, "the parent links from this line form a cycle; it starts a root")
	}
	head := t.Head
	for _, root := range t.Roots {
		if err := c.walk(root, "", pathState{}, head); err != nil {
			return err
		}
		head = nil
	}
	if head != nil {
		// A transcript of side records alone.
		st := pathState{}
		if _, err := c.side(head, "", &st); err != nil {
			return err
		}
	}
	if err := c.leaf(); err != nil {
		return err
	}
	c.tally()
	return nil
}

// walk converts a unit and everything below it. It recurses: a path is
// as deep as its transcript is long, which Go's stacks hold.
func (c *converter) walk(u *claudecode.Unit, parent string, st pathState, head []*claudecode.Line) error {
	start := u.Start()
	tail := parent
	var err error
	if tail == "" {
		if tail, err = c.rootConfig(u, &st); err != nil {
			return err
		}
	}
	if tail, err = c.env(start, tail, &st); err != nil {
		return err
	}
	if len(head) > 0 {
		if tail, err = c.side(head, tail, &st); err != nil {
			return err
		}
	}
	var summary *claudecode.Unit
	switch {
	case u.Response != nil:
		tail, err = c.response(u.Response, tail, &st)
	case start.Err == nil && start.Type == claudecode.TypeSystem && start.Subtype == claudecode.SubtypeCompactBoundary:
		tail, summary, err = c.compaction(u, tail, &st)
	default:
		tail, err = c.line(start, tail, &st)
	}
	if err != nil {
		return err
	}
	for _, l := range u.Lines() {
		if l.UUID != "" {
			c.ends[l.UUID] = tail
		}
	}
	if tail, err = c.side(u.Side, tail, &st); err != nil {
		return err
	}
	children := u.Children
	if summary != nil {
		// The summary is folded into the compaction: its side records
		// and its children follow it.
		c.ends[summary.Start().UUID] = tail
		if tail, err = c.side(summary.Side, tail, &st); err != nil {
			return err
		}
		children = append(append([]*claudecode.Unit(nil), summary.Children...), without(children, summary)...)
	}
	for _, ch := range children {
		if err := c.walk(ch, tail, st, nil); err != nil {
			return err
		}
	}
	return nil
}

func without(us []*claudecode.Unit, x *claudecode.Unit) []*claudecode.Unit {
	var out []*claudecode.Unit
	for _, u := range us {
		if u != x {
			out = append(out, u)
		}
	}
	return out
}

// append adds an entry made from line l, which may be nil: its
// timestamp, and its uuid as the native identity.
func (c *converter) append(parent string, e agentsession.Entry, l *claudecode.Line) (string, error) {
	if l != nil {
		if e.Base().Timestamp.IsZero() {
			e.Base().Timestamp = l.Time()
		}
		if l.UUID != "" {
			if err := c.b.Member(e, "uuid", l.UUID); err != nil {
				return "", err
			}
		}
	}
	return c.b.Append(parent, e)
}

// rootConfig writes the config a root starts with: the model of the
// first response below it.
func (c *converter) rootConfig(u *claudecode.Unit, st *pathState) (string, error) {
	model := firstModel(u)
	if model == "" {
		return "", nil
	}
	e := &agentsession.ConfigEntry{Model: model}
	e.Timestamp = u.Start().Time()
	st.model = model
	return c.append("", e, nil)
}

// firstModel finds the model of the first response at or below u, in
// walk order.
func firstModel(u *claudecode.Unit) string {
	stack := []*claudecode.Unit{u}
	for len(stack) > 0 {
		x := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if x.Response != nil {
			if m := requestModel(x.Response); m != "" {
				return m
			}
		}
		for i := len(x.Children) - 1; i >= 0; i-- {
			stack = append(stack, x.Children[i])
		}
	}
	return ""
}

// requestModel is the model a response was asked of: requestedModel
// when the line has it, the model that answered otherwise.
func requestModel(r *claudecode.Response) string {
	for _, l := range r.Lines {
		if l.IsSynthetic() {
			continue
		}
		if l.RequestedModel != "" {
			return l.RequestedModel
		}
		if l.Message != nil && l.Message.Model != "" {
			return l.Message.Model
		}
	}
	return ""
}

// env writes an env entry where a line's working directory, branch or
// Claude Code version differs from what is in force.
func (c *converter) env(l *claudecode.Line, tail string, st *pathState) (string, error) {
	if l.CWD == "" || l.CWD == st.cwd && l.GitBranch == st.branch && l.Version == st.version {
		return tail, nil
	}
	e := agentsession.NewEnvEntry(l.CWD)
	if l.GitBranch != "" {
		// The branch is the checkout's (RFC 0001, env, since 0.22). Claude
		// Code records no repository root, so the checkout is the one at
		// cwd, and its vcs is the entry's, as the format has a "." checkout
		// carry.
		e.VCS = &agentsession.VCS{System: "git"}
		e.Checkouts = []agentsession.Checkout{{
			Path:   ".",
			VCS:    &agentsession.VCS{System: "git"},
			Branch: agentimport.CheckoutBranch(l.GitBranch),
		}}
		c.addf(agentimport.Lossy, "claudecode/checkout-at-cwd", l,
			"the git branch is the branch of the checkout at the working directory, listed at .; Claude Code records no repository root, so a session run below the root lists its working directory as the checkout's top")
	}
	if l.Version != "" {
		if err := c.b.Member(e, "version", l.Version); err != nil {
			return "", err
		}
		if st.version != "" && st.version != l.Version {
			c.addf(agentimport.Kept, "claudecode/version-change", l,
				"Claude Code changed version mid-session; the env entry's %s:version says from where", Source)
		}
	}
	e.Timestamp = l.Time()
	st.cwd, st.branch, st.version = l.CWD, l.GitBranch, l.Version
	return c.append(tail, e, nil)
}

// leaf names the entry the transcript was last at, after writing what a
// workflow's journal says of this session.
func (c *converter) leaf() error {
	id, err := c.journal(c.lastAt())
	if err != nil || id == "" {
		return err
	}
	return c.b.Leaf(id)
}

// lastAt is where the conversation was once the line the last last-prompt
// record names was written, or the last tree line when that record names
// none it holds; empty when there is no such entry.
func (c *converter) lastAt() string {
	var target *claudecode.Line
	for i := len(c.tr.Lines) - 1; i >= 0; i-- {
		if l := c.tr.Lines[i]; l.Err == nil && l.Type == claudecode.TypeLastPrompt {
			target = c.tree.Line(l.LeafUUID)
			break
		}
	}
	if target == nil {
		for i := len(c.tr.Lines) - 1; i >= 0; i-- {
			if l := c.tr.Lines[i]; l.InTree() && c.tree.Unit(l) != nil {
				target = l
				break
			}
		}
	}
	if target == nil {
		return ""
	}
	return c.ends[target.UUID]
}

// tally accounts for every line of the transcript.
func (c *converter) tally() {
	for _, u := range c.tree.Unplaced {
		if c.disp[u.Line] == agentimport.LineMapped {
			c.addf(agentimport.Dropped, "claudecode/unplaced-result", u.Line,
				"a result for call %s on a line whose other results were written is left out (%s)", u.Block.ToolUseID, u.Why)
		}
	}
	for _, l := range c.tr.Lines {
		d, ok := c.disp[l]
		if !ok {
			d = agentimport.LineDropped
			c.addf(agentimport.Dropped, "claudecode/unreached", l, "the converter did not reach this %s line", l.Type)
		}
		c.report.Line(d)
	}
	for _, e := range c.tr.Errors {
		c.report.Line(agentimport.LineMalformed)
		c.report.Addf(agentimport.Repaired, "claudecode/malformed-line", c.file, e.No, "skipped: %s", agentimport.ErrorText(e.Err))
	}
	for _, no := range c.tr.NULLines {
		c.report.Addf(agentimport.Repaired, "claudecode/nul-bytes", c.file, no, "NUL bytes removed from the line")
	}
}

// custom keeps a whole native line as a custom entry.
func (c *converter) custom(l *claudecode.Line, tail, code string, format string, args ...any) (string, error) {
	return c.customAs(agentimport.Kept, l, tail, code, format, args...)
}

// customAs is custom with the finding's kind given.
func (c *converter) customAs(kind agentimport.Kind, l *claudecode.Line, tail, code string, format string, args ...any) (string, error) {
	e := &agentsession.CustomEntry{NS: Source, Data: c.clean(l.Raw, l)}
	id, err := c.append(tail, e, l)
	if err != nil {
		return "", err
	}
	c.identity(l, "a custom entry's data")
	c.mark(l, agentimport.LineKept)
	c.bind(l, id)
	c.addf(kind, code, l, format, args...)
	return id, nil
}

// identityPaths are the members of a line, by dotted path, that name the
// account, its organization, the user, the machine or the native
// session, which a line carried whole into the session carries.
var identityPaths = [][]string{
	{"sessionId"},
	{"cwd"},
	{"attachment", "organizationUuid"},
	{"attachment", "context", "userEmail"},
}

// identity reports the identity members of a line carried whole into
// the session where lands says, by path; an api-request record's
// classifier contexts too.
func (c *converter) identity(l *claudecode.Line, lands string) {
	var v any
	if json.Unmarshal(l.Raw, &v) != nil {
		return
	}
	for _, p := range identityPaths {
		if has(v, p) {
			c.report.Identity(c.file, l.No, strings.Join(p, "."), lands)
		}
	}
	params, _ := lookup(v, "params").(map[string]any)
	safeguards, _ := params["safeguards"].([]any)
	for _, sg := range safeguards {
		for _, k := range []string{"user_identity", "home_dir"} {
			if has(sg, []string{"classifier_context", k}) {
				c.report.Identity(c.file, l.No, "params.safeguards[].classifier_context."+k, lands)
			}
		}
	}
}

// lookup is v's member k, when v is an object.
func lookup(v any, k string) any {
	m, _ := v.(map[string]any)
	return m[k]
}

// has reports whether v holds a non-empty value at path.
func has(v any, path []string) bool {
	for _, k := range path {
		if v = lookup(v, k); v == nil {
			return false
		}
	}
	s, isString := v.(string)
	return !isString || s != ""
}

// clean makes raw native JSON valid Unicode, as the session format
// needs, and reports a change.
func (c *converter) clean(raw json.RawMessage, l *claudecode.Line) json.RawMessage {
	line := 0
	if l != nil {
		line = l.No
	}
	return c.cleanAt(raw, c.file, line)
}

// cleanAt is clean for a line of the file named.
func (c *converter) cleanAt(raw json.RawMessage, file string, line int) json.RawMessage {
	out, _, err := agentimport.CleanJSON(raw)
	if err != nil {
		// raw came from the reader, which only keeps JSON.
		return raw
	}
	if agentimport.RepeatedMembers(raw) {
		c.report.Addf(agentimport.Repaired, "agentimport/repeated-member", file, line, "an object named a member twice, which I-JSON forbids; the last is kept, as JSON.parse keeps it")
	}
	if agentimport.InvalidText(raw) {
		c.report.Addf(agentimport.Repaired, "agentimport/invalid-text", file, line, "text that was not valid Unicode was replaced with U+FFFD")
	}
	return out
}

// compactJSON is raw with insignificant space removed; raw itself when
// it is not JSON.
func compactJSON(raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return string(raw)
	}
	return b.String()
}

// itemEntry wraps an item.
func itemEntry(item openresponses.Item) *agentsession.ItemEntry {
	return agentsession.NewItemEntry(item)
}

// nonNull returns the members whose value is not null: a null member
// says nothing an absent one does not.
func nonNull(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for k, v := range m {
		if string(bytes.TrimSpace(v)) != "null" {
			out[k] = v
		}
	}
	return out
}

func memberNames(m map[string]json.RawMessage) string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sortStrings(names)
	return strings.Join(names, ", ")
}
