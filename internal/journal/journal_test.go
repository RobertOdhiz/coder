package journal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RobertOdhiz/coder/internal/workspace"
)

func TestJournalResumeAndUndo(t *testing.T) {
	root := t.TempDir()
	ws, _ := workspace.Open(root)
	s, err := Create(root)
	if err != nil {
		t.Fatal(err)
	}
	s.Append(Entry{Type: TypeTask, Content: "add hello"})
	s.Append(Entry{Type: TypeMessage, Role: "assistant", Content: "{}"})
	c1, _ := ws.WriteFile("a.txt", []byte("one\n"))
	j1, _ := s.RecordChange(c1, 1, 0, "")
	c2, _ := ws.WriteFile("a.txt", []byte("two\n"))
	j2, _ := s.RecordChange(c2, 1, 1, "")
	s.Close()

	// Simulate a crash leaving a torn line.
	f, _ := os.OpenFile(filepath.Join(s.Dir, "journal.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"type":"msg","con`)
	f.Close()

	if Latest(root) != s.Dir {
		t.Fatalf("Latest = %q", Latest(root))
	}
	st, err := Load(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Unfinished || st.Task != "add hello" || len(st.Messages) != 1 || len(st.Changes) != 2 {
		t.Fatalf("state = %+v", st)
	}

	s2, err := Reopen(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	wc, err := s2.LoadBefore(j2)
	if err != nil || string(wc.Before) != "one\n" {
		t.Fatalf("before=%q err=%v", wc.Before, err)
	}
	if err := ws.Revert(wc); err != nil {
		t.Fatal(err)
	}
	s2.Append(Entry{Type: TypeRevert, Seq: j2.Seq})
	c3, _ := ws.WriteFile("b.txt", []byte("x"))
	j3, _ := s2.RecordChange(c3, 1, 0, "")
	if j3.Seq != 3 {
		t.Fatalf("seq after reopen = %d, want 3", j3.Seq)
	}
	s2.Append(Entry{Type: TypeDone})
	st, _ = Load(s.Dir)
	if st.Unfinished || len(st.Changes) != 2 || st.Changes[0].Seq != j1.Seq {
		t.Fatalf("state after undo = %+v", st)
	}
}

func TestHistory(t *testing.T) {
	root := t.TempDir()
	s1, _ := Create(root)
	s1.Append(Entry{Type: TypeTask, Content: "fix add"})
	s1.Append(Entry{Type: TypeDone, Content: "Fixed add."})
	s1.Append(Entry{Type: TypeTask, Content: "explain cart"})
	s1.Append(Entry{Type: TypeAbort, Content: "interrupted"})
	s1.Close()
	time.Sleep(5 * time.Millisecond) // session ids are timestamps
	s2, _ := Create(root)
	s2.Append(Entry{Type: TypeTask, Content: "what is x?"})
	s2.Append(Entry{Type: TypeDone, Content: "x is 1."})
	s2.Close()
	h := History(root, 10)
	if len(h) != 3 || h[0].Task != "fix add" || h[0].Result != "Fixed add." || !h[1].Stopped || h[2].Task != "what is x?" {
		t.Fatalf("history = %+v", h)
	}
	if h := History(root, 2); len(h) != 2 || h[0].Task != "explain cart" {
		t.Fatalf("limit: %+v", h)
	}
}
