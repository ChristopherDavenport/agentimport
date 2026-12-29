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
