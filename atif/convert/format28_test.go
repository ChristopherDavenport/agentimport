package convert

import (
	"slices"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentimport"
	"github.com/ChristopherDavenport/agentimport/internal/doccheck"
	"github.com/ChristopherDavenport/agentsession"
	"github.com/ChristopherDavenport/agentsession/export"
	"github.com/ChristopherDavenport/openresponses"
)

// builder28 appends entries to a session a second apart.
func builder28(t *testing.T, h agentsession.Header) (*agentsession.Session, func(agentsession.Entry) string) {
	t.Helper()
	at := time.Date(2026, 12, 27, 9, 0, 0, 0, time.UTC)
	h.CreatedAt, h.Harness = at, &agentsession.Harness{Name: "rb", Version: "1"}
	s := agentsession.New(h)
	return s, func(e agentsession.Entry) string {
		t.Helper()
		at = at.Add(time.Second)
		e.Base().Timestamp = at
		id, err := s.Append(e)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
}

// withoutEntries makes a document one of an exporter before format 0.17,
// which is mapped from its steps.
func withoutEntries(m map[string]any) {
	delete(m["extra"].(map[string]any)["agentsession"].(map[string]any), export.ExtraEntries)
}

// calleesSession is a session of an agent in another system and a child the
// host started, each of which says something in an event its from_link ties
// to its link (RFC 0001, item, since 0.28), as does the output of a call that
// reads the child's work, and the child.
func calleesSession(t *testing.T) (s, child *agentsession.Session) {
	t.Helper()
	s, add := builder28(t, agentsession.Header{ID: "fl-main"})
	event := func(id, link string) {
		t.Helper()
		item, err := openresponses.UnmarshalItem([]byte(`{"type":"agenttool:event","id":"` + id + `","name":"a2a.message","data":{"text":"Halfway."}}`))
		if err != nil {
			t.Fatal(err)
		}
		e := agentsession.NewItemEntry(item)
		e.FromLink, e.Source = link, &agentsession.Trigger{Kind: "source-event", Ref: id, Source: "agents"}
		add(e)
	}
	child, addChild := builder28(t, agentsession.Header{ID: agentsession.SpawnedSessionID("fl-main", "helper"), ParentSession: "fl-main", SpawnedBy: "helper"})
	addChild(agentsession.NewItemEntry(openresponses.UserText("Help.")))
	addChild(agentsession.NewItemEntry(openresponses.AssistantText("Halfway.")))
	add(&agentsession.ConfigEntry{Model: "m-1"})
	spawned := add(agentsession.NewSpawnLink(child.ID(), "helper"))
	add(agentsession.NewItemEntry(openresponses.UserText("Ask both.")))
	call := add(&agentsession.ItemEntry{Item: &openresponses.FunctionCall{CallID: "call_1", Name: "agent_send", Arguments: `{}`}, ResponseID: "resp_1"})
	add(&agentsession.ResponseEntry{ResponseID: "resp_1", Model: "m-1", Status: openresponses.ResponseStatusCompleted})
	add(agentsession.NewDispatch("call_1", call))
	elsewhere := add(agentsession.NewCalleeSubsessionLink("call_1", agentsession.Callee{URL: "https://agent.example.invalid/a2a", Task: "task-1"}))
	add(agentsession.NewItemEntry(openresponses.NewFunctionCallOutput("call_1", "started")))
	event("elsewhere/1", elsewhere)
	event("helper/1", spawned)
	// A later call that reads the helper's work.
	add(&agentsession.ItemEntry{Item: &openresponses.FunctionCall{CallID: "call_2", Name: "agent_read", Arguments: `{}`}, ResponseID: "resp_2"})
	add(&agentsession.ResponseEntry{ResponseID: "resp_2", Model: "m-1", Status: openresponses.ResponseStatusCompleted})
	read := agentsession.NewItemEntry(openresponses.NewFunctionCallOutput("call_2", "Halfway."))
	read.FromLink = spawned
	add(read)
	if err := s.VerifyRecords(s.Leaf()); err != nil {
		t.Fatal(err)
	}
	return s, child
}

// TestFromLinkOfAnyCallee imports a document whose items name a callee's
// link in from_link. Rebuilt from its entries every one is as exported;
// mapped from its steps, one whose child was converted names the link
// written for it, and one whose link the mapping writes none for keeps the
// name as atif:from_link, where the import was refused.
func TestFromLinkOfAnyCallee(t *testing.T) {
	s, child := calleesSession(t)
	document := func(t *testing.T, held, entries bool) string {
		t.Helper()
		tr, err := export.At(s, s.Leaf())
		if err != nil {
			t.Fatal(err)
		}
		doc, err := export.ToATIF(tr, export.Options{Subsessions: func(id string) (*agentsession.Session, error) {
			if held && id == child.ID() {
				return child, nil
			}
			return nil, nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		if !entries {
			delete(doc.Extra[export.ExtraAgentSession].(map[string]any), export.ExtraEntries)
			for _, sub := range doc.SubagentTrajectories {
				delete(sub.Extra[export.ExtraAgentSession].(map[string]any), export.ExtraEntries)
			}
		}
		path := t.TempDir() + "/trajectory.json"
		if err := export.WriteDocument(path, doc); err != nil {
			t.Fatal(err)
		}
		return path
	}
	got := reread(t, convertFixture(t, document(t, true, true), Options{}).Sessions[0])
	for _, e := range s.Path(s.Leaf()) {
		if _, ok := got.Entry(e.Base().ID); !ok {
			t.Errorf("rebuilt: %T %s is not rebuilt to its id", e, e.Base().ID)
		}
	}
	for _, tt := range []struct {
		name       string
		held, slim bool
		links      int // items naming a link of the session, an output among them
		kept       int // items keeping the name as atif:from_link
	}{
		{"the child in the document", true, false, 2, 1},
		{"no child", false, false, 0, 3},
		{"slim", false, true, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := convertFixture(t, document(t, tt.held, false), Options{Slim: tt.slim})
			doccheck.Check(t, Source, res.Report)
			got := reread(t, res.Sessions[0])
			links, kept, outputs := 0, 0, 0
			for _, e := range got.Entries() {
				it, ok := e.(*agentsession.ItemEntry)
				if !ok {
					continue
				}
				_, output := it.Item.(*openresponses.FunctionCallOutput)
				if output && (it.FromLink != "" || it.Unknown[Source+":from_link"] != nil) {
					outputs++
				}
				if it.FromLink != "" {
					links++
					if l, ok := got.Entry(it.FromLink); !ok || l.EntryType() != agentsession.TypeLink {
						t.Errorf("from_link names %s, no link of the session", it.FromLink)
					}
				}
				if _, ok := it.Unknown[Source+":from_link"]; ok {
					kept++
				}
			}
			if outputs != 1 && !tt.slim {
				t.Errorf("%d outputs carry the name, want the one that read the child's work", outputs)
			}
			if links != tt.links || kept != tt.kept {
				t.Errorf("%d items name a link and %d keep the name, want %d and %d", links, kept, tt.links, tt.kept)
			}
			if !slices.Contains(res.Report.Codes(), "atif/from-link") {
				t.Errorf("no atif/from-link finding: %v", res.Report.Codes())
			}
		})
	}
}

// TestSummaryRequestRebuilt imports a document of a session folded by a
// compaction that records the request of its summary (RFC 0001, Request of a
// summary, since 0.28). The exporter's document starts at the fold, so the
// history the request held is not in it: the compaction, a new entry, keeps
// the request as atif:request and claims no hash its path does not rebuild,
// and holds no item, which its step alone shows.
func TestSummaryRequestRebuilt(t *testing.T) {
	s, add := builder28(t, agentsession.Header{ID: "sr-main"})
	add(&agentsession.ConfigEntry{Model: "m-1"})
	add(agentsession.NewItemEntry(openresponses.UserText("First.")))
	kept := add(agentsession.NewItemEntry(openresponses.UserText("Second.")))
	comp, err := s.Compact(kept, openresponses.UserText("Summary."))
	if err != nil {
		t.Fatal(err)
	}
	comp.Request = &agentsession.SummaryRequest{Config: agentsession.Settings{Model: "m-2"}, Items: openresponses.Items{openresponses.UserText("Summarise.")}}
	if comp.Request.RequestHash, err = s.SummaryHashFor("", comp); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(add(comp)); err != nil {
		t.Fatal(err)
	}
	add(agentsession.NewItemEntry(openresponses.UserText("Third.")))
	for _, tt := range []struct {
		name string
		slim bool
		edit func(map[string]any)
	}{{"entries", false, nil}, {"slim", true, nil}, {"steps", false, withoutEntries}} {
		t.Run(tt.name, func(t *testing.T) {
			res := convertFixture(t, exportDoc(t, s, tt.edit), Options{Slim: tt.slim})
			doccheck.Check(t, Source, res.Report)
			var got *agentsession.CompactionEntry
			for _, e := range reread(t, res.Sessions[0]).Entries() {
				if c, ok := e.(*agentsession.CompactionEntry); ok {
					got = c
				}
			}
			if got == nil {
				t.Fatal("no compaction")
			}
			_, keptMember := got.Unknown[Source+":request"]
			if got.Request != nil || keptMember != (tt.edit == nil && !tt.slim) {
				t.Errorf("request %+v, atif:request kept %v", got.Request, keptMember)
			}
			if _, ok := got.Unknown["item"]; ok {
				t.Error("the compaction holds its step's item")
			}
			reported := slices.ContainsFunc(res.Report.Findings, func(f agentimport.Finding) bool { return f.Code == "atif/request-not-rebuilt" })
			if reported != (tt.edit == nil) {
				t.Errorf("atif/request-not-rebuilt reported %v", reported)
			}
		})
	}
}

// TestNoHashNotGiven: a response from before a fold is in the exporter's
// document without the history its request held, and one after it holds
// everything: imported either way, every hash the session claims verifies,
// and the original's is kept and reported where it does not.
func TestNoHashNotGiven(t *testing.T) {
	s, add := builder28(t, agentsession.Header{ID: "rh-main"})
	add(&agentsession.ConfigEntry{Model: "m-1"})
	turn := func(id, text string) string {
		t.Helper()
		asked := add(agentsession.NewItemEntry(openresponses.UserText(text)))
		add(&agentsession.ItemEntry{Item: openresponses.AssistantText("Yes."), ResponseID: id})
		r := &agentsession.ResponseEntry{ResponseID: id, Model: "m-1", Status: openresponses.ResponseStatusCompleted, RequestHash: "sha256:x"}
		if err := s.SetRequestHash(r); err != nil {
			t.Fatal(err)
		}
		if err := s.Verify(add(r)); err != nil {
			t.Fatal(err)
		}
		return asked
	}
	turn("resp_1", "First.")
	kept := turn("resp_2", "Second.")
	comp, err := s.Compact(kept, openresponses.UserText("Summary."))
	if err != nil {
		t.Fatal(err)
	}
	add(comp)
	turn("resp_3", "Third.")
	for _, tt := range []struct {
		name string
		slim bool
		edit func(map[string]any)
	}{{"entries", false, nil}, {"entries, slim", true, nil}, {"steps", false, withoutEntries}, {"steps, slim", true, withoutEntries}} {
		t.Run(tt.name, func(t *testing.T) {
			res := convertFixture(t, exportDoc(t, s, tt.edit), Options{Slim: tt.slim})
			doccheck.Check(t, Source, res.Report)
			got := reread(t, res.Sessions[0])
			claimed, named, responses := 0, 0, 0
			for _, e := range got.Entries() {
				r, ok := e.(*agentsession.ResponseEntry)
				if !ok {
					continue
				}
				responses++
				if r.RequestHash != "" {
					claimed++
					if err := got.Verify(r.ID); err != nil {
						t.Errorf("%s: %v", r.ResponseID, err)
					}
				}
				if r.Unknown[Source+":request_hash"] != nil {
					named++
				}
			}
			reported := 0
			for _, f := range res.Report.Findings {
				if f.Code == "atif/request-not-rebuilt" {
					reported++
				}
			}
			// The one before the fold, and none after it.
			want := 1
			if tt.slim {
				want = 0
			}
			if responses != 2 || claimed != 1 || reported != 1 || named != want {
				t.Errorf("%d responses, %d claim a hash, %d reported, %d kept as atif:request_hash; want 2, 1, 1, %d", responses, claimed, reported, named, want)
			}
		})
	}
}
