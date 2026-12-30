package claudecode

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Workflow is one run of the Workflow tool: the directory
// subagents/workflows/<name>, which holds its agents' transcripts and
// their journal. The agents are among [Session.Agents].
type Workflow struct {
	// Name is the run's directory name, wf_<id>.
	Name string
	// Journal is its journal.jsonl; nil when it has none.
	Journal *Journal
}

// Journal is a workflow run's journal.jsonl.
type Journal struct {
	Records []*JournalRecord
	// Errors lists the lines that are not JSON objects, which the reader
	// skipped, and NULLines those it removed NUL bytes from.
	Errors   []LineError
	NULLines []int
}

// LineCount is the number of lines the journal had.
func (j *Journal) LineCount() int { return len(j.Records) + len(j.Errors) }

// JournalRecord is one line of a journal: that an agent started, or what
// it returned.
type JournalRecord struct {
	Type    string          `json:"type"`
	Key     string          `json:"key"`
	AgentID string          `json:"agentId"`
	Result  json.RawMessage `json:"result"`

	Members

	// No is the line number, from 1, and Raw the line as read.
	No  int             `json:"-"`
	Raw json.RawMessage `json:"-"`
}

type plainRecord JournalRecord

// UnmarshalJSON decodes a record, keeping undeclared members.
func (r *JournalRecord) UnmarshalJSON(data []byte) error {
	return decode(data, (*plainRecord)(r), &r.Members)
}

// MarshalJSON writes the record back as it was read.
func (r JournalRecord) MarshalJSON() ([]byte, error) {
	return encode(plainRecord(r), &r.Members)
}

func readJournal(p string) (*Journal, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	j := &Journal{}
	err = eachLine(f, func(no int, raw []byte, tooLong bool) {
		if tooLong {
			j.Errors = append(j.Errors, LineError{No: no, Err: errTooLong})
			return
		}
		raw, nul := trimLine(raw)
		if nul {
			j.NULLines = append(j.NULLines, no)
		}
		if len(raw) == 0 {
			j.Errors = append(j.Errors, LineError{No: no, Err: errEmptyLine})
			return
		}
		var m map[string]json.RawMessage
		err := json.Unmarshal(raw, &m)
		if err == nil && m == nil {
			err = errors.New("not an object")
		}
		if err != nil {
			j.Errors = append(j.Errors, LineError{No: no, Err: err})
			return
		}
		r := &JournalRecord{}
		if json.Unmarshal(raw, r) != nil {
			// A record of another shape is still kept whole.
			r = &JournalRecord{}
			_ = json.Unmarshal(m["type"], &r.Type)
			_ = json.Unmarshal(m["agentId"], &r.AgentID)
		}
		r.No, r.Raw = no, slices.Clone(raw)
		j.Records = append(j.Records, r)
	})
	return j, err
}

// Unread is a file or directory under subagents/ that was not read: one
// the reader does not understand, or one under workflows/ it could not
// read, Err saying why.
type Unread struct {
	// Path is relative to the session's directory, with slashes.
	Path string
	// Files is how many files it is: 1, or those under a directory,
	// counted up to MaxUnreadFiles, More saying there are more.
	Files int
	More  bool
	Err   error
}

// MaxUnread bounds the paths not understood that [Session.Unread] lists,
// and MaxUnreadFiles the files counted under one.
const (
	MaxUnread      = 100
	MaxUnreadFiles = 10000
)

// subagents reads <session>/subagents, dir, into s. A session need not
// have one. A sub-agent's file there that cannot be read fails the
// session; what is under workflows/ is listed as unread instead, and the
// rest read.
func (s *Session) subagents(dir string) error {
	entries, err := os.ReadDir(dir)
	// Only the directory itself may be missing: a file gone from under
	// it, or a link to none, is a sub-agent not read.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	direct := agentSet{}
	var runs []*Agent
	err = s.each(entries, dir, "subagents", func(e os.DirEntry, p, rel string) (bool, error) {
		if e.Name() != "workflows" || !e.IsDir() {
			return direct.read(e, p)
		}
		runs = s.workflows(p, rel)
		return true, nil
	})
	s.Agents = append(direct.sorted(), runs...)
	return err
}

// workflows reads the runs under dir and returns their agents.
func (s *Session) workflows(dir, rel string) []*Agent {
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.unreadable(rel, err)
		return nil
	}
	var out []*Agent
	// No reader of an entry here fails: each lists what it cannot read.
	_ = s.each(entries, dir, rel, func(e os.DirEntry, p, rel string) (bool, error) {
		// A symlink is not a directory here, as to FindSessions; it is
		// still counted as a run, one not read.
		if e.Type()&fs.ModeSymlink != 0 {
			s.Workflows = append(s.Workflows, &Workflow{Name: e.Name()})
		}
		if !e.IsDir() {
			return false, nil
		}
		w := &Workflow{Name: e.Name()}
		s.Workflows = append(s.Workflows, w)
		out = append(out, s.run(w, p, rel)...)
		return true, nil
	})
	return out
}

// run reads one run's directory into w and returns its agents.
func (s *Session) run(w *Workflow, dir, rel string) []*Agent {
	entries, err := os.ReadDir(dir)
	if err != nil {
		s.unreadable(rel, err)
		return nil
	}
	agents := agentSet{}
	// An agent whose transcript cannot be read is left out, meta file and
	// all: the finding for the transcript stands for it.
	var lost []string
	_ = s.each(entries, dir, rel, func(e os.DirEntry, p, rel string) (bool, error) {
		if e.Name() == "journal.jsonl" && !e.IsDir() {
			j, err := readJournal(p)
			if err != nil {
				s.unreadable(rel, err)
				return true, nil
			}
			w.Journal = j
			return true, nil
		}
		ok, err := agents.read(e, p)
		if err != nil {
			s.unreadable(rel, err)
			if id, isTranscript := strings.CutSuffix(e.Name(), ".jsonl"); isTranscript {
				lost = append(lost, strings.TrimPrefix(id, "agent-"))
			}
		}
		return ok, nil
	})
	for _, id := range lost {
		delete(agents, id)
	}
	out := agents.sorted()
	for _, a := range out {
		a.Workflow = w.Name
	}
	return out
}

// each calls read for each of the entries of dir, which is rel in the
// session's directory, and records as unread each one read does not take.
func (s *Session) each(entries []os.DirEntry, dir, rel string, read func(e os.DirEntry, p, rel string) (bool, error)) error {
	for _, e := range entries {
		p, r := filepath.Join(dir, e.Name()), path.Join(rel, e.Name())
		ok, err := read(e, p, r)
		if err != nil {
			return err
		}
		if !ok {
			s.unread(e, p, r)
		}
	}
	return nil
}

func (s *Session) unread(e os.DirEntry, p, rel string) {
	if len(s.Unread) >= MaxUnread {
		s.MoreUnread++
		return
	}
	u := Unread{Path: rel, Files: 1}
	if e.IsDir() {
		u.Files = 0
		// The count is all that is wanted, so what cannot be listed is
		// left out of it rather than failing the session.
		_ = filepath.WalkDir(p, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if u.Files == MaxUnreadFiles {
				u.More = true
				return fs.SkipAll
			}
			u.Files++
			return nil
		})
	}
	s.Unread = append(s.Unread, u)
}

// unreadable lists what could not be read, past MaxUnread too: each may be
// an agent lost, which a count among unknown files would hide.
func (s *Session) unreadable(rel string, err error) {
	s.Unread = append(s.Unread, Unread{Path: rel, Files: 1, Err: err})
}

// agentSet gathers the agents of one directory, by ID.
type agentSet map[string]*Agent

// read reads one entry of a directory of agents, when it is an agent's
// transcript or meta file.
func (set agentSet) read(e os.DirEntry, p string) (bool, error) {
	name, ok := strings.CutPrefix(e.Name(), "agent-")
	if !ok || e.IsDir() {
		return false, nil
	}
	agent := func(id string) *Agent {
		a := set[id]
		if a == nil {
			a = &Agent{ID: id}
			set[id] = a
		}
		return a
	}
	if id, ok := strings.CutSuffix(name, ".meta.json"); ok {
		data, err := os.ReadFile(p)
		if err != nil {
			return true, err
		}
		a := agent(id)
		m := &AgentMeta{}
		if err := json.Unmarshal(data, m); err != nil {
			// A meta file that does not decode is not fatal: the agent is
			// read without it, and the caller told.
			a.MetaRaw, a.MetaErr = data, err
			return true, nil
		}
		m.Raw = data
		a.Meta = m
		return true, nil
	}
	if id, ok := strings.CutSuffix(name, ".jsonl"); ok {
		t, err := ReadFile(p)
		if err != nil {
			return true, fmt.Errorf("sub-agent transcript: %w", err)
		}
		agent(id).Transcript = t
		return true, nil
	}
	return false, nil
}

func (set agentSet) sorted() []*Agent {
	out := make([]*Agent, 0, len(set))
	for _, a := range set {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b *Agent) int { return strings.Compare(a.ID, b.ID) })
	return out
}
