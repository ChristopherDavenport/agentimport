package convert

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/claudecode"
	"github.com/ChristopherDavenport/agentsession"
	"github.com/ChristopherDavenport/openresponses"
)

// sessionsByNative maps each session of res after the first to its native
// agent ID.
func sessionsByNative(t *testing.T, res *agentimport.Result) map[string]*agentsession.Session {
	t.Helper()
	out := map[string]*agentsession.Session{}
	for _, s := range res.Sessions[1:] {
		var src agentimport.Source
		if err := json.Unmarshal(s.Header().Extra[agentimport.SourceMember], &src); err != nil {
			t.Fatal(err)
		}
		out[src.NativeID] = s
	}
	return out
}

func journalOf(s *agentsession.Session) []string {
	var out []string
	for _, e := range s.Entries() {
		if c, ok := e.(*agentsession.CustomEntry); ok && c.NS == journalNS {
			var r struct{ Type, AgentID string }
			_ = json.Unmarshal(c.Data, &r)
			out = append(out, r.Type+" "+r.AgentID)
		}
	}
	return out
}

func verifyLinks(t *testing.T, res *agentimport.Result) {
	t.Helper()
	for _, s := range res.Sessions {
		err := s.VerifyLinks(func(id string) (*agentsession.Session, error) {
			for _, c := range res.Sessions {
				if c.Header().ID == id {
					return c, nil
				}
			}
			return nil, fmt.Errorf("no session %s", id)
		})
		if err != nil {
			t.Error(err)
		}
	}
}

// TestWorkflow: a session with one Workflow call and three agents is four
// sessions, the agents linked to the call as its subsessions.
func TestWorkflow(t *testing.T) {
	_, res := convertFixture(t, fixtures(t)["workflow"], Options{})
	if len(res.Sessions) != 4 {
		t.Fatalf("%d sessions; want main and three agents", len(res.Sessions))
	}
	verifyLinks(t, res)
	main := reread(t, res.Sessions[0])
	links := map[string]*agentsession.LinkEntry{}
	answered := false
	for _, e := range main.Entries() {
		switch e := e.(type) {
		case *agentsession.LinkEntry:
			links[e.Session] = e
			// The call's output is the launch's acknowledgement.
			if !answered {
				t.Error("a link precedes the call's output")
			}
		case *agentsession.ItemEntry:
			if _, ok := e.Item.(*openresponses.FunctionCallOutput); ok {
				answered = true
				if len(e.Parents) != 0 {
					t.Errorf("the output names %v as leaves it answers from", e.Parents)
				}
			}
		}
	}
	if len(links) != 3 {
		t.Fatalf("%d links, want 3", len(links))
	}
	children := sessionsByNative(t, res)
	for _, id := range []string{"b0001", "b0002", "b0003"} {
		h := children[id].Header()
		l := links[h.ID]
		if l == nil || l.Rel != agentsession.RelSubsession || l.CallID != "toolu_WF" {
			t.Fatalf("%s: link %+v", id, l)
		}
		var meta struct{ AgentType string }
		_ = json.Unmarshal(h.Extra[Source+":agent_meta"], &meta)
		if h.ParentSession != main.Header().ID || h.SpawnedBy != "toolu_WF" || meta.AgentType != "workflow-subagent" ||
			string(h.Extra[Source+":workflow"]) != `"wf_0a1b2c3d-001"` {
			t.Errorf("%s: header %+v", id, h)
		}
	}
	// Each agent holds its own records; that of one with no transcript is
	// the parent's.
	for s, want := range map[*agentsession.Session]string{
		children["b0001"]: "started b0001,result b0001",
		children["b0002"]: "started b0002,result b0002",
		children["b0003"]: "started b0003",
		res.Sessions[0]:   "result b0009",
	} {
		if got := strings.Join(journalOf(reread(t, s)), ","); got != want {
			t.Errorf("journal %q, want %q", got, want)
		}
	}
	var unread []string
	for _, f := range res.Report.Findings {
		switch f.Code {
		case "claudecode/subagents-unread":
			unread = append(unread, f.Detail)
		case "claudecode/workflow-inferred", "claudecode/workflow-unmatched":
			t.Errorf("a run its result names: %+v", f)
		}
	}
	want := []string{
		`"subagents/later" is not read (files: 2)`,
		`"subagents/workflows/#1/scratch.txt" is not read (files: 1)`,
	}
	if !slices.Equal(unread, want) {
		t.Errorf("unread %q, want %q", unread, want)
	}
	// Slim drops the journal and still accounts for its lines.
	_, slim := convertFixture(t, fixtures(t)["workflow"], Options{Slim: true})
	for _, s := range slim.Sessions {
		if got := journalOf(s); got != nil {
			t.Errorf("slim keeps %v", got)
		}
	}
}

// TestWorkflowMatch: how a run is matched to the call that launched it,
// and that it is not guessed.
func TestWorkflowMatch(t *testing.T) {
	const sid = "33333333-3333-4333-8333-000000000001"
	const env = `"isSidechain":false,"cwd":"/work/demo","sessionId":"` + sid + `"`
	type call struct{ id, input, result, sidecar string }
	type link struct{ call, finding string }
	const (
		run1, run2 = "wf_aaaa", "wf_bbbb"
		unmatched  = "claudecode/workflow-unmatched"
		inferred   = "claudecode/workflow-inferred"
	)
	for _, tc := range []struct {
		name  string
		calls []call
		runs  []string
		meta  string // the toolUseId of the first run's agent
		want  []link // one per run
	}{
		{name: "named in the result's text", calls: []call{{id: "A", result: "Run ID: wf_aaaa."}, {id: "B", result: "Run ID: wf_bbbb"}},
			runs: []string{run1, run2}, want: []link{{call: "A"}, {call: "B"}}},
		{name: "named in the sidecar, at depth", calls: []call{{id: "A", result: "ok"}, {id: "B", result: "ok", sidecar: `{"x":[{"dir":"/p/workflows/wf_aaaa/"}]}`}},
			runs: []string{run1}, want: []link{{call: "B"}}},
		{name: "a longer name is another", calls: []call{{id: "A", result: "wf_aaaa-2 wf_aaaab"}, {id: "B", result: "ok"}},
			runs: []string{run1}, want: []link{{finding: unmatched}}},
		{name: "one call, one run", calls: []call{{id: "A", result: "ok"}},
			runs: []string{run1}, want: []link{{call: "A", finding: inferred}}},
		{name: "one call, two runs", calls: []call{{id: "A", result: "ok"}},
			runs: []string{run1, run2}, want: []link{{finding: unmatched}, {finding: unmatched}}},
		{name: "two calls, none naming", calls: []call{{id: "A", result: "ok"}, {id: "B", result: "ok"}},
			runs: []string{run1}, want: []link{{finding: unmatched}}},
		{name: "no call", runs: []string{run1}, want: []link{{finding: unmatched}}},
		{name: "a resume", calls: []call{{id: "A", result: "wf_aaaa"}, {id: "B", input: `{"resumeFromRunId":"wf_aaaa"}`, result: "wf_aaaa"}},
			runs: []string{run1}, want: []link{{call: "A"}}},
		{name: "two name it and neither resumes", calls: []call{{id: "A", result: "wf_aaaa"}, {id: "B", result: "wf_aaaa"}},
			runs: []string{run1}, want: []link{{finding: unmatched}}},
		{name: "the meta file's call beats the result's", calls: []call{{id: "A", result: "wf_aaaa"}, {id: "B", result: "ok"}},
			runs: []string{run1}, meta: "B", want: []link{{call: "B"}}},
		{name: "a meta file naming a call not held", calls: []call{{id: "A", result: "ok"}},
			runs: []string{run1}, meta: "Z", want: []link{{finding: unmatched}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name string, lines ...string) {
				p := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			lines := []string{`{"type":"user","uuid":"u0","parentUuid":null,"timestamp":"2026-09-01T10:00:00Z","message":{"role":"user","content":"go"},` + env + `}`}
			last := "u0"
			for i, c := range tc.calls {
				input, sidecar := c.input, c.sidecar
				if input == "" {
					input = `{"name":"review"}`
				}
				if sidecar == "" {
					sidecar = `{}`
				}
				lines = append(lines,
					fmt.Sprintf(`{"type":"assistant","uuid":"a%d","parentUuid":%q,"timestamp":"2026-09-01T10:00:01Z","message":{"id":"m%d","role":"assistant","model":"x","content":[{"type":"tool_use","id":%q,"name":"Workflow","input":%s}]},%s}`, i, last, i, c.id, input, env),
					fmt.Sprintf(`{"type":"user","uuid":"r%d","parentUuid":"a%d","timestamp":"2026-09-01T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":%q}]},"toolUseResult":%s,%s}`, i, i, c.id, c.result, sidecar, env))
				last = fmt.Sprintf("r%d", i)
			}
			write(sid+".jsonl", lines...)
			for i, run := range tc.runs {
				agent := filepath.Join(sid, "subagents", "workflows", run, fmt.Sprintf("agent-c%d", i))
				write(agent+".jsonl", fmt.Sprintf(`{"type":"user","uuid":"c%d","parentUuid":null,"timestamp":"2026-09-01T10:00:03Z","message":{"role":"user","content":"part"},"isSidechain":true,"agentId":"c%d","sessionId":%q}`, i, i, sid))
				if i == 0 && tc.meta != "" {
					write(agent+".meta.json", `{"agentType":"workflow-subagent","toolUseId":"`+tc.meta+`"}`)
				}
			}
			_, res := convertFixture(t, filepath.Join(dir, sid+".jsonl"), Options{})
			verifyLinks(t, res)
			children := sessionsByNative(t, res)
			findings := map[string]int{}
			for _, f := range res.Report.Findings {
				findings[f.Code]++
			}
			wantFindings := map[string]int{}
			for i, w := range tc.want {
				h := children[fmt.Sprintf("c%d", i)].Header()
				if h.ParentSession != sid || h.SpawnedBy != w.call {
					t.Errorf("run %d: parent %s spawned_by %q, want %q", i, h.ParentSession, h.SpawnedBy, w.call)
				}
				if w.finding != "" {
					wantFindings[w.finding]++
				}
			}
			for _, code := range []string{unmatched, inferred} {
				if findings[code] != wantFindings[code] {
					t.Errorf("%d %s findings, want %d", findings[code], code, wantFindings[code])
				}
			}
		})
	}
}

// TestSubagentsUnreadable: a file or directory under workflows/ that
// cannot be read is a finding and the rest of the session converts; a
// sub-agent's own directly under subagents/ fails the session, as a
// missing subagents directory does not.
func TestSubagentsUnreadable(t *testing.T) {
	const sid = "55555555-5555-4555-8555-000000000001"
	// The agents of the bad run, of the good one and directly under
	// subagents/, and the runs' names, none of which the report may hold.
	const bad, good, own = "zzbad", "zzgood", "zzown"
	const badRun, goodRun = "wf_aaaa", "wf_bbbb"
	build := func(t *testing.T) (main, sub string) {
		dir := t.TempDir()
		sub = filepath.Join(dir, sid, "subagents")
		write := func(p string, lines ...string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		agent := func(dir, id string) {
			write(filepath.Join(dir, "agent-"+id+".jsonl"), fmt.Sprintf(`{"type":"user","uuid":"%s","parentUuid":null,"timestamp":"2026-09-01T10:00:03Z","message":{"role":"user","content":"part"},"isSidechain":true,"agentId":"%s","sessionId":"%s"}`, id, id, sid))
			write(filepath.Join(dir, "agent-"+id+".meta.json"), `{"agentType":"workflow-subagent"}`)
		}
		main = filepath.Join(dir, sid+".jsonl")
		write(main, `{"type":"user","uuid":"u0","parentUuid":null,"timestamp":"2026-09-01T10:00:00Z","message":{"role":"user","content":"go"},"sessionId":"`+sid+`"}`)
		agent(sub, own)
		for run, id := range map[string]string{badRun: bad, goodRun: good} {
			agent(filepath.Join(sub, "workflows", run), id)
			write(filepath.Join(sub, "workflows", run, "journal.jsonl"), `{"type":"started","key":"k","agentId":"`+id+`"}`)
		}
		return main, sub
	}
	// dangle leaves a link to nothing in p's place, as a file removed
	// under a reader is; deny takes p's permissions away.
	dangle := func(t *testing.T, p string) {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(t.TempDir(), "none"), p); err != nil {
			t.Skip(err)
		}
	}
	deny := func(t *testing.T, p string) {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, info.Mode()) })
		if f, err := os.Open(p); err == nil {
			f.Close()
			t.Skip("permissions do not stop this user")
		}
	}
	const gone, denied = "no such file or directory", "permission denied"

	for _, p := range []string{"agent-" + own + ".jsonl", "agent-" + own + ".meta.json"} {
		for name, spoil := range map[string]func(*testing.T, string){"dangling": dangle, "denied": deny} {
			t.Run(name+" "+p, func(t *testing.T) {
				main, sub := build(t)
				spoil(t, filepath.Join(sub, p))
				if s, err := claudecode.Open(main); err == nil {
					t.Errorf("opened with %d agents and unread %+v; want an error", len(s.Agents), s.Unread)
				}
			})
		}
	}

	run := filepath.Join("workflows", badRun)
	for _, tc := range []struct {
		name, path string
		spoil      func(*testing.T, string)
		want       string // the finding's path
		why        string
		agents     []string
	}{
		{"denied workflows", "workflows", deny, "subagents/workflows", denied, []string{own}},
		{"denied run", run, deny, "subagents/workflows/#1", denied, []string{own, good}},
		{"denied journal", filepath.Join(run, "journal.jsonl"), deny, "subagents/workflows/#1/journal.jsonl", denied, []string{own, bad, good}},
		{"dangling journal", filepath.Join(run, "journal.jsonl"), dangle, "subagents/workflows/#1/journal.jsonl", gone, []string{own, bad, good}},
		{"denied transcript", filepath.Join(run, "agent-"+bad+".jsonl"), deny, "subagents/workflows/#1/agent-<id>.jsonl", denied, []string{own, good}},
		{"dangling transcript", filepath.Join(run, "agent-"+bad+".jsonl"), dangle, "subagents/workflows/#1/agent-<id>.jsonl", gone, []string{own, good}},
		{"denied meta", filepath.Join(run, "agent-"+bad+".meta.json"), deny, "subagents/workflows/#1/agent-<id>.meta.json", denied, []string{own, bad, good}},
		{"dangling meta", filepath.Join(run, "agent-"+bad+".meta.json"), dangle, "subagents/workflows/#1/agent-<id>.meta.json", gone, []string{own, bad, good}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main, sub := build(t)
			tc.spoil(t, filepath.Join(sub, tc.path))
			// convertFixture checks that the tally is of the lines read.
			_, res := convertFixture(t, main, Options{})
			verifyLinks(t, res)
			children := sessionsByNative(t, res)
			var got []string
			for id := range children {
				got = append(got, id)
			}
			slices.Sort(got)
			want := slices.Sorted(slices.Values(tc.agents))
			if !slices.Equal(got, want) {
				t.Errorf("agents %v, want %v", got, want)
			}
			var found []string
			for _, f := range res.Report.Findings {
				switch f.Code {
				case "claudecode/subagents-unreadable":
					found = append(found, f.Detail)
				case "claudecode/agent-meta-only":
					t.Errorf("an unread transcript is reported as never written: %+v", f)
				}
			}
			lost := ""
			if strings.HasSuffix(tc.want, ".jsonl") && !strings.HasSuffix(tc.want, "journal.jsonl") {
				lost = "; its agent is not converted and its usage is not counted"
			}
			if w := []string{fmt.Sprintf("%q could not be read: %s%s", tc.want, tc.why, lost)}; !slices.Equal(found, w) {
				t.Errorf("findings %q, want %q", found, w)
			}
			noNames(t, res, badRun, goodRun, bad, good)
		})
	}

	// A symlinked run is not entered, and is named by its place.
	t.Run("symlinked run", func(t *testing.T) {
		main, sub := build(t)
		p := filepath.Join(sub, run)
		outside := filepath.Join(t.TempDir(), "elsewhere")
		if err := os.Rename(p, outside); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, p); err != nil {
			t.Skip(err)
		}
		_, res := convertFixture(t, main, Options{})
		if n := len(res.Sessions); n != 3 {
			t.Errorf("%d sessions, want the main one and two agents", n)
		}
		var found []string
		for _, f := range res.Report.Findings {
			if f.Code == "claudecode/subagents-unread" {
				found = append(found, f.Detail)
			}
		}
		if w := []string{`"subagents/workflows/#1" is not read (files: 1)`}; !slices.Equal(found, w) {
			t.Errorf("findings %q, want %q", found, w)
		}
		noNames(t, res, badRun, goodRun, bad)
	})
}

// noNames checks that the report holds none of the native names given.
func noNames(t *testing.T, res *agentimport.Result, names ...string) {
	t.Helper()
	raw, err := json.Marshal(res.Report)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if strings.Contains(string(raw), n) {
			t.Errorf("the report names %s", n)
		}
	}
}
