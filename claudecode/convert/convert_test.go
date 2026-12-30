package convert

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/claudecode"
	"github.com/ChristopherDavenport/agentimport/internal/doccheck"
	"github.com/ChristopherDavenport/agentsession"
	"github.com/ChristopherDavenport/openresponses"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// fixtures lists the fixture directories under testdata, each holding
// one session's main transcript and its subagents directory.
func fixtures(t *testing.T) map[string]string {
	t.Helper()
	dirs, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, d := range dirs {
		if !d.IsDir() || d.Name() == "fuzz" {
			continue
		}
		matches, err := filepath.Glob(filepath.Join("testdata", d.Name(), "*.jsonl"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("%s: want one main transcript, have %v", d.Name(), matches)
		}
		out[d.Name()] = matches[0]
	}
	return out
}

// convertFixture converts a fixture and checks what every conversion
// must hold: every line accounted for, every code documented.
func convertFixture(t *testing.T, path string, opts Options) (*claudecode.Session, *agentimport.Result) {
	t.Helper()
	s, err := claudecode.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Convert(s, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := s.Main.LineCount()
	for _, a := range s.Agents {
		if a.Transcript != nil {
			want += a.Transcript.LineCount()
		}
	}
	for _, w := range s.Workflows {
		if w.Journal != nil {
			want += w.Journal.LineCount()
		}
	}
	if got := res.Report.Lines(); got != want {
		t.Errorf("the report accounts for %d lines; the files hold %d", got, want)
	}
	if n := res.Report.Tally[agentimport.LineDropped]; n > 0 {
		for _, f := range res.Report.Findings {
			if f.Code == "claudecode/unreached" {
				t.Errorf("unreached line: %+v", f)
			}
		}
	}
	doccheck.Check(t, Source, res.Report)
	return s, res
}

// TestGolden converts each fixture and compares every session, as
// written, and the report with the golden files.
func TestGolden(t *testing.T) {
	for name, path := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			_, res := convertFixture(t, path, Options{})
			dir := filepath.Join("testdata", name, "golden")
			got := map[string][]byte{}
			for i, s := range res.Sessions {
				var b bytes.Buffer
				if err := agentsession.Write(&b, s); err != nil {
					t.Fatal(err)
				}
				got[fmt.Sprintf("%d.jsonl", i)] = b.Bytes()
			}
			var rep bytes.Buffer
			if err := res.Report.WriteText(&rep); err != nil {
				t.Fatal(err)
			}
			got["report.txt"] = rep.Bytes()
			if *update {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				for f, data := range got {
					if err := os.WriteFile(filepath.Join(dir, f), data, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				return
			}
			files, _ := os.ReadDir(dir)
			if len(files) != len(got) {
				t.Errorf("golden has %d files; the conversion made %d", len(files), len(got))
			}
			for f, data := range got {
				want, err := os.ReadFile(filepath.Join(dir, f))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(want, data) {
					t.Errorf("%s differs from golden; run go test -update and review the diff\ngot:\n%s", f, data)
				}
			}
		})
	}
}

// reread writes a session and reads it back, as a reader of the file
// sees it.
func reread(t *testing.T, s *agentsession.Session) *agentsession.Session {
	t.Helper()
	var b bytes.Buffer
	if err := agentsession.Write(&b, s); err != nil {
		t.Fatal(err)
	}
	r, err := agentsession.Read(&b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// contextAtLeaf renders the context a reader resumes with, one short
// line per item.
func contextAtLeaf(t *testing.T, s *agentsession.Session) []string {
	t.Helper()
	ctx, err := s.Context()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, it := range ctx.Items {
		switch it := it.(type) {
		case *openresponses.Message:
			line := string(it.Role) + ": " + it.Text()
			for _, p := range it.Content {
				if r, ok := p.(*openresponses.Refusal); ok {
					line += " [refused: " + r.Refusal + "]"
				}
			}
			out = append(out, line)
		case *openresponses.FunctionCall:
			out = append(out, "call "+it.CallID+" "+it.Name+" "+it.Arguments)
		case *openresponses.FunctionCallOutput:
			out = append(out, "output "+it.CallID)
		case *openresponses.ReasoningItem:
			out = append(out, "reasoning")
		default:
			out = append(out, it.ItemType())
		}
	}
	return out
}

func TestContexts(t *testing.T) {
	fx := fixtures(t)
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"plain", []string{"user: What is two plus two?", "reasoning", "assistant: Four."}},
		// Both parallel results are on the path, after the response,
		// and the model's own arguments, which the CLI echoes, are
		// replayed only when the snapshot says it does: here it does
		// not, so the normalised input stands.
		{"parallel", []string{
			"user: List and read.", "reasoning",
			`call toolu_A Bash {"command":"ls -la"}`, `call toolu_B Read {"file_path":"/work/demo/b.png"}`,
			"output toolu_A", "output toolu_B",
			`call toolu_C Bash {"command":"false"}`, "output toolu_C",
			`call toolu_D Bash {"command":"rm -rf /tmp/x"}`, "output toolu_D",
			"assistant: Done.",
		}},
		// The leaf is the branch the last last-prompt names, not the
		// one written last.
		{"rewind", []string{"user: Name a colour.", "assistant: Blue.", "user: Name a fruit.", "assistant: Apple."}},
		// The summary, then the preserved turn, then what followed.
		{"compaction", []string{
			"user: Summary: the first task was done.",
			"user: Second task.", "assistant: Second done.",
			"user: Third task.", "assistant: Third done.",
		}},
		// The snapshot says the CLI echoes the model's arguments.
		// The attachment and the meta line written between the two
		// calls stay on the path, after the results, where Claude Code
		// sends them.
		{"between", []string{
			"user: Two commands.",
			`call toolu_P Bash {"command":"pwd"}`, `call toolu_Q Bash {"command":"ls"}`,
			"output toolu_P", "output toolu_Q",
			"user: <system-reminder>The user did not see that output.</system-reminder>",
			"user: <system-reminder>Meta note.</system-reminder>",
			"assistant: Both ran.",
		}},
		// Blocks and lines of shapes the package does not type keep
		// their place: the server tool result is an anthropic item, the
		// line whose apiBlockIndex is a string is a custom entry the
		// rest still hangs from, null blocks are left out, and the
		// synthetic line's call never reaches the context.
		{"crafted", []string{
			"user: Fetch it.", "anthropic.server_tool_use", "anthropic.web_fetch_tool_result",
			"user: after nulls", "user: Keep going.", "assistant: Done.",
		}},
		{"context", []string{
			"user: <local-command-caveat>Caveat.</local-command-caveat>",
			"system: <system-reminder>Today is 2026-09-01.</system-reminder>",
			"user: Run it.",
			`call toolu_X Bash {"command":"echo hi"}`, "output toolu_X",
			// One rendering of the queued prompt, the one sent.
			"system: <system-reminder>The user sent: later (mid-turn)</system-reminder>",
			"user: Refuse this.",
			"assistant: I can't help with that. [refused: Declined for safety.]",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, res := convertFixture(t, fx[tc.name], Options{})
			got := contextAtLeaf(t, reread(t, res.Sessions[0]))
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("context at the leaf:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestSubagents(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["subagents"], Options{})
	main := reread(t, res.Sessions[0])
	mainID := main.Header().ID
	byNative := map[string]*agentsession.Session{}
	for _, s := range res.Sessions[1:] {
		var src agentimport.Source
		if err := json.Unmarshal(s.Header().Extra[agentimport.SourceMember], &src); err != nil {
			t.Fatal(err)
		}
		byNative[src.NativeID] = s
	}
	if len(res.Sessions) != 6 {
		t.Fatalf("%d sessions; want main and five agents", len(res.Sessions))
	}
	links := map[string]*agentsession.LinkEntry{}
	var outputs []*agentsession.ItemEntry
	var sources []*agentsession.Trigger
	for _, e := range main.Entries() {
		switch e := e.(type) {
		case *agentsession.LinkEntry:
			links[e.CallID] = e
		case *agentsession.ItemEntry:
			if _, ok := e.Item.(*openresponses.FunctionCallOutput); ok {
				outputs = append(outputs, e)
			}
			if e.Source != nil {
				sources = append(sources, e.Source)
			}
		}
	}
	// The agent the call waited for is a subsession; the ones it only
	// started, and the team member, are peers.
	for call, tc := range map[string]struct{ agent, rel string }{
		"toolu_AG": {"a0001", agentsession.RelPeer},
		"toolu_FK": {"a0002", agentsession.RelPeer},
		"toolu_SY": {"a0005", agentsession.RelSubsession},
		"toolu_TM": {"ateam-0003", agentsession.RelPeer},
	} {
		l, child := links[call], byNative[tc.agent]
		if l == nil || child == nil {
			t.Fatalf("%s: link %v, session %v", call, l, child)
		}
		want := agentsession.SubsessionID(mainID, call)
		h := child.Header()
		spawned := ""
		if tc.rel == agentsession.RelSubsession {
			spawned = call
		}
		if l.Rel != tc.rel || l.Session != want || h.ID != want || h.ParentSession != mainID || h.SpawnedBy != spawned {
			t.Errorf("%s: link %s %s, header id %s parent %s spawned_by %q", call, l.Rel, l.Session, h.ID, h.ParentSession, h.SpawnedBy)
		}
	}
	err := main.VerifyLinks(func(id string) (*agentsession.Session, error) {
		for _, s := range res.Sessions {
			if s.Header().ID == id {
				return s, nil
			}
		}
		return nil, fmt.Errorf("no session %s", id)
	})
	if err != nil {
		t.Error(err)
	}
	// The waited-for agent's output names its leaf.
	sync := byNative["a0005"]
	var named bool
	for _, o := range outputs {
		if o.Item.(*openresponses.FunctionCallOutput).CallID == "toolu_SY" {
			named = len(o.Parents) == 1 && o.Parents[0].Session == sync.Header().ID && o.Parents[0].Entry == sync.Leaf()
		}
	}
	if !named {
		t.Error("the subsession's output does not name its leaf")
	}
	// The peer's report names it as its source.
	if len(sources) != 1 || sources[0].Kind != "peer" || sources[0].Ref != "a0001" || sources[0].Source != Source {
		t.Errorf("sources = %+v", sources)
	}
	// The fork's copy of the parent's response carries no usage.
	for _, e := range byNative["a0002"].Entries() {
		if r, ok := e.(*agentsession.ResponseEntry); ok && r.ResponseID == "msg_31" {
			if r.Usage != nil || string(r.Unknown["claudecode:copied"]) != "true" {
				t.Errorf("copied response = %+v", r)
			}
		}
	}
	lone := byNative["ateam-0006"].Header()
	if lone.ParentSession != mainID || lone.SpawnedBy != "" {
		t.Errorf("unlinked agent header = %+v", lone)
	}
}

// TestDecision checks that a call the user refused is a reject decision
// before its output, by a human, with the output as its reason.
func TestDecision(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["parallel"], Options{})
	s := reread(t, res.Sessions[0])
	var d *agentsession.DecisionEntry
	for _, e := range s.Entries() {
		if x, ok := e.(*agentsession.DecisionEntry); ok {
			d = x
		}
	}
	if d == nil {
		t.Fatal("no decision")
	}
	if d.CallID != "toolu_D" || d.Verdict != agentsession.VerdictReject || d.By != agentsession.ByHuman ||
		d.Reason != "The user doesn't want to proceed with this tool use." {
		t.Errorf("decision = %+v", d)
	}
	call, _ := s.Entry(d.Target)
	if fc, ok := call.(*agentsession.ItemEntry).Item.(*openresponses.FunctionCall); !ok || fc.CallID != "toolu_D" {
		t.Errorf("decision target = %+v", call)
	}
}

// TestLeaf checks that a session whose native leaf is on an earlier
// branch resumes there, at the end of the response, outputs and all.
func TestLeaf(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["rewind"], Options{})
	s := reread(t, res.Sessions[0])
	leaf, _ := s.Entry(s.Leaf())
	r, ok := leaf.(*agentsession.ResponseEntry)
	if !ok || r.ResponseID != "msg_11" {
		t.Errorf("leaf = %T %+v; want the response msg_11", leaf, leaf)
	}
}

// TestSlimUnrendered checks that a slim conversion drops an attachment
// that rendered nothing into the request, which the model never saw,
// and reports the drop; without Slim it is a custom entry.
func TestSlimUnrendered(t *testing.T) {
	for _, slim := range []bool{false, true} {
		_, res := convertFixture(t, fixtures(t)["identity"], Options{Slim: slim})
		var b bytes.Buffer
		if err := agentsession.Write(&b, res.Sessions[0]); err != nil {
			t.Fatal(err)
		}
		if got := bytes.Contains(b.Bytes(), []byte(`"credential_org"`)); got == slim {
			t.Errorf("slim %v: output holds the credential_org attachment: %v", slim, got)
		}
		want := agentimport.Kept
		if slim {
			want = agentimport.Dropped
		}
		n := 0
		for _, f := range res.Report.Findings {
			if f.Code == "claudecode/attachment-unrendered" {
				n++
				if f.Kind != want || f.Line != 2 {
					t.Errorf("slim %v: %+v; want %s at line 2", slim, f, want)
				}
			}
		}
		if n != 1 {
			t.Errorf("slim %v: %d attachment-unrendered findings, want 1", slim, n)
		}
		// The attachment's line, and the request log's, which Slim
		// drops too.
		if slim && res.Report.Tally[agentimport.LineDropped] != 2 {
			t.Errorf("slim: tally %v; want the attachment's and the request log's lines dropped", res.Report.Tally)
		}
	}
}

// TestIdentity converts a session whose lines name the account's email,
// its organization, the login name and home directory, and the native
// session: the report lists each member carried into the session by
// path and count, and holds none of their values.
func TestIdentity(t *testing.T) {
	values := []string{"sam@example.test", "0a000000-0000-4000-8000-00000000a001", "sam-login", "/home/sam", "11111111-1111-4111-8111-0000000000d1"}
	for _, tc := range []struct {
		slim bool
		want map[string]int
	}{
		{false, map[string]int{
			"sessionId": 3, "cwd": 2, "attachment.organizationUuid": 1, "attachment.context.userEmail": 2,
			"params.safeguards[].classifier_context.user_identity": 1, "params.safeguards[].classifier_context.home_dir": 1,
		}},
		// Slim drops the unrendered attachment, the request log and the
		// attachment's payload; the email stays in the rendered text.
		{true, map[string]int{"sessionId": 1, "cwd": 1, "attachment.context.userEmail": 1}},
	} {
		_, res := convertFixture(t, fixtures(t)["identity"], Options{Slim: tc.slim})
		got := map[string]int{}
		for _, g := range res.Report.Groups() {
			if g.Code == agentimport.IdentityCode {
				for _, p := range g.Paths {
					got[p.Path] = p.Count
				}
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("slim %v: identity paths %v, want %v", tc.slim, got, tc.want)
		}
		raw, err := json.Marshal(res.Report)
		if err != nil {
			t.Fatal(err)
		}
		var text bytes.Buffer
		if err := res.Report.WriteText(&text); err != nil {
			t.Fatal(err)
		}
		for _, v := range values {
			if strings.Contains(string(raw), v) || strings.Contains(text.String(), v) {
				t.Errorf("slim %v: the report holds the value %q", tc.slim, v)
			}
		}
	}
}

// TestIdentityAgents: the report of a session with sub-agents names
// no agent by its ID, in a finding's file or its detail; it counts the
// agentId members carried.
func TestIdentityAgents(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["subagents"], Options{})
	raw, err := json.Marshal(res.Report)
	if err != nil {
		t.Fatal(err)
	}
	var text bytes.Buffer
	if err := res.Report.WriteText(&text); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a0001", "a0002", "a0004", "a0005", "ateam-0003", "ateam-0006"} {
		if strings.Contains(string(raw), id) || strings.Contains(text.String(), id) {
			t.Errorf("the report names agent %s", id)
		}
	}
	if !strings.Contains(text.String(), "agentId") {
		t.Error("the report does not count the agentId members")
	}
}

// TestSlim checks that a slim conversion leaves the sidecars out and
// still accounts for them.
func TestSlim(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["parallel"], Options{Slim: true})
	var b bytes.Buffer
	if err := agentsession.Write(&b, res.Sessions[0]); err != nil {
		t.Fatal(err)
	}
	for _, member := range []string{`"claudecode:tool_use_result"`, `"claudecode:line"`, `"claudecode:message"`} {
		if bytes.Contains(b.Bytes(), []byte(member)) {
			t.Errorf("slim output holds %s", member)
		}
	}
	dropped := false
	for _, f := range res.Report.Findings {
		if f.Code == "claudecode/tool-use-result" && f.Kind == agentimport.Dropped {
			dropped = true
		}
	}
	if !dropped {
		t.Error("the sidecar drop is not reported")
	}
}

// TestSkillRead converts a Skill call whose instructions Claude Code
// sends as a hidden message after the call's output: the session holds
// agentskill's read record after that message, naming the call, the
// skill, its SKILL.md and the digest of the text served.
func TestSkillRead(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["skill"], Options{})
	s := res.Sessions[0]
	var rec *agentsession.CustomEntry
	var callID string
	for _, e := range s.Entries() {
		if it, ok := e.(*agentsession.ItemEntry); ok {
			if fc, ok := it.Item.(*openresponses.FunctionCall); ok && fc.Name == "Skill" {
				callID = fc.CallID
			}
		}
		if c, ok := e.(*agentsession.CustomEntry); ok && c.NS == agentimport.SkillReadNS {
			rec = c
		}
	}
	if rec == nil {
		t.Fatal("no agentskill:read record")
	}
	if rec.CallID == "" || rec.CallID != callID {
		t.Errorf("the record names call %q, want %q", rec.CallID, callID)
	}
	text := "Base directory for this skill: /work/demo/.claude/skills/docs-style\n\n# docs-style\n\nWrite short sentences."
	var want agentimport.SkillRead
	want.Name, want.Location = "docs-style", "/work/demo/.claude/skills/docs-style/SKILL.md"
	want.Served(text)
	var got agentimport.SkillRead
	if err := json.Unmarshal(rec.Data, &got); err != nil || got.Name != want.Name || got.Location != want.Location ||
		got.Path != "" || got.Bytes == nil || *got.Bytes != *want.Bytes || got.SHA256 != want.SHA256 {
		t.Errorf("record %s, want %+v", rec.Data, want)
	}
	parent, _ := s.Entry(rec.Parent)
	if it, ok := parent.(*agentsession.ItemEntry); !ok || it.Visible == nil || *it.Visible {
		t.Errorf("the record follows %T, want the hidden message that carried the skill", parent)
	}
}

// TestInstructionLayers converts instruction layers Claude Code sends as
// messages: each message composed from one layer names it in
// instructions_part, with the well-known source (an instruction file,
// memory, the skill catalogue) and the file; one composed from several
// names none, which is reported.
func TestInstructionLayers(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["layers"], Options{})
	var got []string
	for _, e := range res.Sessions[0].Entries() {
		if it, ok := e.(*agentsession.ItemEntry); ok {
			if ls := it.Layers(); ls != nil {
				var names []string
				for _, p := range ls {
					names = append(names, p.Source+" "+p.ID)
				}
				if it.InstructionsLayers != nil {
					got = append(got, "["+strings.Join(names, ", ")+"]")
				} else {
					got = append(got, names[0])
				}
			} else {
				got = append(got, "-")
			}
		}
	}
	// A memory file of a type Claude Code has not been seen to write
	// names no layer.
	// A message of several files names each, in message order (format
	// 0.18); one of a single file keeps the single form.
	want := []string{"[agentsmd /work/demo/CLAUDE.md, agentmemory /home/u/.claude/projects/demo/memory/MEMORY.md]", "agentmemory /home/u/.claude/projects/demo/memory/MEMORY.md", "agentskill ", "-", "agentsmd /work/demo/pkg/CLAUDE.md", "-", "-"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("instructions_part:\n%q\nwant\n%q", got, want)
	}
	if slices.Contains(res.Report.Codes(), "claudecode/instructions-layers") {
		t.Errorf("a message of known files is reported as naming none: %v", res.Report.Codes())
	}
}

// TestPublished: with derivation, each Bash call whose output says what
// it published is followed by a derived agentimport:published record
// carrying its call_id; a quiet command yields none. Without it the
// conversion writes no derived entry.
func TestPublished(t *testing.T) {
	for _, derive := range []bool{false, true} {
		_, res := convertFixture(t, fixtures(t)["published"], Options{Derive: derive})
		var recs []*agentsession.CustomEntry
		for _, e := range res.Sessions[0].Entries() {
			if c, ok := e.(*agentsession.CustomEntry); ok && c.NS == agentimport.PublishedNS {
				recs = append(recs, c)
			}
		}
		if !derive {
			if len(recs) != 0 {
				t.Errorf("without derivation: %d records", len(recs))
			}
			continue
		}
		if len(recs) != 2 {
			t.Fatalf("%d published records, want 2", len(recs))
		}
		want := []string{`{"refs":[{"kind":"branch","ref":"feat","remote":"github.com:acme/demo.git"}]}`, `{"refs":[{"kind":"pull_request","url":"https://github.com/acme/demo/pull/42"}]}`}
		for i, r := range recs {
			if string(r.Data) != want[i] || r.CallID == "" || !strings.Contains(string(r.Unknown[agentimport.DerivedMember]), r.CallID) {
				t.Errorf("record %d: %s call %q derived %s", i, r.Data, r.CallID, r.Unknown[agentimport.DerivedMember])
			}
			parent, _ := res.Sessions[0].Entry(r.Parent)
			if it, ok := parent.(*agentsession.ItemEntry); !ok || openresponses.CallID(it.Item) != r.CallID {
				t.Errorf("record %d follows %T, not its call's output", i, parent)
			}
		}
	}
	// A session derivation wrote to says so, and with which rules, in
	// its header, since the entries after a derived one have other ids.
	for _, derive := range []bool{false, true} {
		var res *agentimport.Result
		_, res = convertFixture(t, fixtures(t)["published"], Options{Derive: derive})
		var src agentimport.Source
		if err := json.Unmarshal(res.Sessions[0].Header().Extra[agentimport.SourceMember], &src); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(src.Derived, ","); (derive && got != strings.Join(agentimport.DeriveRules, ",")) || (!derive && got != "") {
			t.Errorf("derive %v: agentimport:source derived %q", derive, got)
		}
	}
}

// TestHumanOnlyTyped: a prompt's origin kind human is the item's
// source kind human only on input the person typed (format 0.21). A
// message Claude Code composed, one marked isMeta, a compact summary or
// one whose promptSource is system, is marked composed with the kind
// system, though its origin says human, and its origin stays in the
// line's members.
func TestHumanOnlyTyped(t *testing.T) {
	const sid = "22222222-2222-4222-8222-000000000001"
	env := `"isSidechain":false,"userType":"external","entrypoint":"cli","cwd":"/work/demo","version":"2.1.290","sessionId":"` + sid + `"`
	lines := []string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-09-01T10:00:01Z","message":{"role":"user","content":"typed"},"promptSource":"typed","origin":{"kind":"human"},` + env + `}`,
		`{"type":"user","uuid":"u2","parentUuid":"u1","timestamp":"2026-09-01T10:00:02Z","message":{"role":"user","content":"meta"},"isMeta":true,"origin":{"kind":"human"},` + env + `}`,
		`{"type":"user","uuid":"u3","parentUuid":"u2","timestamp":"2026-09-01T10:00:03Z","message":{"role":"user","content":"system"},"promptSource":"system","origin":{"kind":"human"},` + env + `}`,
		`{"type":"user","uuid":"u4","parentUuid":"u3","timestamp":"2026-09-01T10:00:04Z","message":{"role":"user","content":"accepted"},"promptSource":"suggestion_accepted","origin":{"kind":"human"},` + env + `}`,
		`{"type":"user","uuid":"u5","parentUuid":"u4","timestamp":"2026-09-01T10:00:05Z","message":{"role":"user","content":"report"},"isMeta":true,"origin":{"kind":"peer","from":"a1"},` + env + `}`,
	}
	path := filepath.Join(t.TempDir(), sid+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, res := convertFixture(t, path, Options{})
	var got []string
	for _, e := range res.Sessions[0].Entries() {
		it, ok := e.(*agentsession.ItemEntry)
		if !ok {
			continue
		}
		m, ok := it.Item.(*openresponses.Message)
		if !ok || m.Role != openresponses.RoleUser {
			continue
		}
		kind := "-"
		if it.Source != nil {
			kind = it.Source.Kind
		}
		var line map[string]json.RawMessage
		_ = json.Unmarshal(it.Unknown[Source+":line"], &line)
		_, kept := line["origin"]
		got = append(got, fmt.Sprintf("%s:%s:%v:%d", m.Content.Text(), kind, kept, agentsession.WordsOf(it)))
	}
	want := []string{
		"typed:human:false:" + fmt.Sprint(agentsession.WordsPerson),
		"meta:system:true:" + fmt.Sprint(agentsession.WordsComposed),
		"system:system:true:" + fmt.Sprint(agentsession.WordsComposed),
		"accepted:human:false:" + fmt.Sprint(agentsession.WordsPerson),
		"report:peer:false:" + fmt.Sprint(agentsession.WordsComposed),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("sources:\n%q\nwant\n%q", got, want)
	}
	if !slices.Contains(res.Report.Codes(), "claudecode/composed-human") {
		t.Errorf("no claudecode/composed-human: %v", res.Report.Codes())
	}
}
