// Package journal persists every session step to an append-only JSONL file
// under .coder/sessions/<id>/ so work survives crashes and interruptions,
// and file changes can be undone.
package journal

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/RobertOdhiz/coder/internal/workspace"
)

// KeepSessions is how many session directories are retained.
const KeepSessions = 10

// Entry types.
const (
	TypeTask    = "task"   // user started a task
	TypeMessage = "msg"    // a conversation message (for resume)
	TypeChange  = "change" // a file was changed
	TypeRevert  = "revert" // a change was undone
	TypeDone    = "done"   // task finished (Content = summary)
	TypeAbort   = "abort"  // task stopped by user or error
)

// Entry is one journal line.
type Entry struct {
	Time    time.Time `json:"t"`
	Type    string    `json:"type"`
	Role    string    `json:"role,omitempty"`
	Content string    `json:"content,omitempty"`
	Change  *Change   `json:"change,omitempty"`
	Seq     int       `json:"seq,omitempty"` // for revert: which change
}

// Change is the journaled form of a workspace.Change. File contents are
// stored as backup files rather than inline to keep the journal small.
type Change struct {
	Seq     int          `json:"seq"`
	Path    string       `json:"path"`
	Op      workspace.Op `json:"op"`
	Backup  string       `json:"backup,omitempty"` // file holding Before
	Added   int          `json:"added"`
	Removed int          `json:"removed"`
	Diff    string       `json:"diff,omitempty"`
}

// Session is an open journal.
type Session struct {
	ID  string
	Dir string

	mu      sync.Mutex
	f       *os.File
	nextSeq int
}

func sessionsDir(root string) string { return filepath.Join(root, ".coder", "sessions") }

// Create starts a new session and prunes old ones.
func Create(root string) (*Session, error) {
	id := time.Now().Format("20060102-150405.000")
	dir := filepath.Join(sessionsDir(root), id)
	if err := os.MkdirAll(filepath.Join(dir, "backups"), 0o755); err != nil {
		return nil, err
	}
	s, err := open(dir)
	if err != nil {
		return nil, err
	}
	prune(root)
	return s, nil
}

// Reopen continues appending to an existing session.
func Reopen(dir string) (*Session, error) {
	s, err := open(dir)
	if err != nil {
		return nil, err
	}
	entries, err := Read(dir)
	if err != nil {
		s.Close()
		return nil, err
	}
	for _, e := range entries {
		if e.Change != nil && e.Change.Seq >= s.nextSeq {
			s.nextSeq = e.Change.Seq + 1
		}
	}
	return s, nil
}

func open(dir string) (*Session, error) {
	p := filepath.Join(dir, "journal.jsonl")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	// A crash mid-write can leave a torn final line; terminate it so the
	// next entry starts on its own line instead of being corrupted too.
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, st.Size()-1); err == nil && last[0] != '\n' {
			f.Write([]byte{'\n'})
		}
	}
	return &Session{ID: filepath.Base(dir), Dir: dir, f: f, nextSeq: 1}, nil
}

// Append writes and fsyncs one entry.
func (s *Session) Append(e Entry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appendLocked(e)
}

func (s *Session) appendLocked(e Entry) error {
	if s.f == nil {
		return errors.New("journal closed")
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := s.f.Write(b); err != nil {
		return err
	}
	return s.f.Sync()
}

// RecordChange backs up the prior content and journals the change.
func (s *Session) RecordChange(c workspace.Change, added, removed int, diff string) (Change, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	jc := Change{Seq: s.nextSeq, Path: c.Path, Op: c.Op, Added: added, Removed: removed, Diff: diff}
	s.nextSeq++
	if c.Before != nil {
		jc.Backup = fmt.Sprintf("%d.bak", jc.Seq)
		if err := os.WriteFile(filepath.Join(s.Dir, "backups", jc.Backup), c.Before, 0o644); err != nil {
			return jc, err
		}
	}
	return jc, s.appendLocked(Entry{Type: TypeChange, Change: &jc})
}

// LoadBefore reconstructs the workspace.Change needed to revert jc.
func (s *Session) LoadBefore(jc Change) (workspace.Change, error) {
	wc := workspace.Change{Path: jc.Path, Op: jc.Op}
	if jc.Backup != "" {
		b, err := os.ReadFile(filepath.Join(s.Dir, "backups", jc.Backup))
		if err != nil {
			return wc, err
		}
		wc.Before = b
	}
	return wc, nil
}

// Close flushes and closes the journal. Safe to call more than once.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// Read loads all entries, tolerating a torn final line from a crash.
func Read(dir string) ([]Entry, error) {
	f, err := os.Open(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

// State summarizes a session for resume and undo.
type State struct {
	Dir        string
	Task       string   // most recent task
	Unfinished bool     // that task has no done/abort marker
	Messages   []Entry  // conversation of the most recent task
	Changes    []Change // all changes not yet reverted, oldest first
}

// Load computes the State of the session in dir.
func Load(dir string) (State, error) {
	entries, err := Read(dir)
	if err != nil {
		return State{}, err
	}
	st := State{Dir: dir}
	reverted := map[int]bool{}
	var all []Change
	for _, e := range entries {
		switch e.Type {
		case TypeTask:
			st.Task, st.Unfinished, st.Messages = e.Content, true, nil
		case TypeMessage:
			st.Messages = append(st.Messages, e)
		case TypeChange:
			all = append(all, *e.Change)
		case TypeRevert:
			reverted[e.Seq] = true
		case TypeDone, TypeAbort:
			st.Unfinished = false
		}
	}
	for _, c := range all {
		if !reverted[c.Seq] {
			st.Changes = append(st.Changes, c)
		}
	}
	return st, nil
}

// Turn is one finished task from an earlier session, for showing the
// conversation history.
type Turn struct {
	When    time.Time
	Task    string
	Result  string // the final answer or summary
	Stopped bool   // ended with an error or interruption
}

// History returns up to n of the most recent finished tasks from earlier
// sessions, oldest first.
func History(root string, n int) []Turn {
	ids := list(root)
	var out []Turn
	for i := len(ids) - 1; i >= 0 && len(out) < n; i-- {
		entries, err := Read(filepath.Join(sessionsDir(root), ids[i]))
		if err != nil {
			continue
		}
		var turns []Turn
		var cur *Turn
		for _, e := range entries {
			switch e.Type {
			case TypeTask:
				turns = append(turns, Turn{When: e.Time, Task: e.Content})
				cur = &turns[len(turns)-1]
			case TypeDone:
				if cur != nil {
					cur.Result = e.Content
				}
			case TypeAbort:
				if cur != nil {
					cur.Result, cur.Stopped = e.Content, true
				}
			}
		}
		out = append(turns, out...)
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}

// Latest returns the most recent session directory, or "" if none.
func Latest(root string) string {
	ids := list(root)
	if len(ids) == 0 {
		return ""
	}
	return filepath.Join(sessionsDir(root), ids[len(ids)-1])
}

func list(root string) []string {
	ents, err := os.ReadDir(sessionsDir(root))
	if err != nil {
		return nil
	}
	var ids []string
	for _, e := range ents {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	sort.Strings(ids)
	return ids
}

func prune(root string) {
	ids := list(root)
	for len(ids) > KeepSessions {
		os.RemoveAll(filepath.Join(sessionsDir(root), ids[0]))
		ids = ids[1:]
	}
}
