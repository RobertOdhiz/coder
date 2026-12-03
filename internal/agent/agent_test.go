package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

// fakeOllama replays scripted actions as streamed /api/chat responses.
func fakeOllama(t *testing.T, script []string, reviews ...string) (*ollama.Client, *[]ollama.ChatRequest) {
	var mu sync.Mutex
	var reqs []ollama.ChatRequest
	// Scripted reviewer and checker replies share "reviews"; each kind
	// takes the next one meant for it, and approves when none is left.
	var revs, checks, writes []string
	for _, r := range reviews {
		if w, ok := strings.CutPrefix(r, "WRITER:"); ok {
			writes = append(writes, w)
		} else if strings.Contains(r, "answers_question") {
			checks = append(checks, r)
		} else {
			revs = append(revs, r)
		}
	}
	i, ri, ci, wi := 0, 0, 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ollama.ChatRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		var reply string
		if len(req.Messages) > 0 && strings.HasPrefix(req.Messages[0].Content, "You rewrite a draft") { // writer call
			reply = "" // keeps the draft
			if wi < len(writes) {
				reply = writes[wi]
			}
			wi++
		} else if strings.Contains(string(req.Format), `"answers_question"`) { // checker call
			if req.Model == "independent-reviewer" {
				reqs = append(reqs, req)
			}
			reply = `{"answers_question":true,"unsupported":"","ok":true}`
			if ci < len(checks) {
				reply = checks[ci]
			}
			ci++
		} else if strings.Contains(string(req.Format), `"complete"`) { // reviewer call
			reply = `{"problems":"","complete":true}`
			if ri < len(revs) {
				reply = revs[ri]
			}
			ri++
		} else {
			reqs = append(reqs, req)
			reply = `{"thought":"done","tool":"finish","message":"out of script"}`
			if i < len(script) {
				reply = script[i]
			}
			i++
			// Scripted coder finishes may omit the report's "next" field.
			if strings.Contains(string(req.Format), `"next"`) && strings.Contains(reply, `"tool":"finish"`) && !strings.Contains(reply, `"next"`) {
				reply = strings.TrimSuffix(reply, "}") + `,"next":"add more tests"}`
			}
		}
		mu.Unlock()
		// Stream in two chunks to exercise reassembly.
		half := len(reply) / 2
		for _, part := range []string{reply[:half], reply[half:]} {
			b, _ := json.Marshal(map[string]any{"message": map[string]string{"role": "assistant", "content": part}, "done": false})
			fmt.Fprintf(w, "%s\n", b)
		}
		fmt.Fprintln(w, `{"done":true,"prompt_eval_count":100,"eval_count":20}`)
	}))
	t.Cleanup(srv.Close)
	return &ollama.Client{Base: srv.URL, HTTP: srv.Client()}, &reqs
}

func newAgent(t *testing.T, script []string, cfg config.Config, reviews ...string) (*Agent, *[]ollama.ChatRequest) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, ".coder"), 0o755)
	ws, _ := workspace.Open(root)
	j, err := journal.Create(ws.Root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	c, reqs := fakeOllama(t, script, reviews...)
	return &Agent{Client: c, WS: ws, Journal: j, Config: cfg, Model: "m", NumCtx: 8192, Threads: 2}, reqs
}

// drain runs the agent, auto-answering approvals with dec.
func drain(a *Agent, task string, dec Decision) []Event {
	ch := make(chan Event, 16)
	go a.Run(context.Background(), task, nil, ch)
	var evs []Event
	for e := range ch {
		evs = append(evs, e)
		if ap, ok := e.(EvApproval); ok {
			ap.Reply <- dec
		}
		if _, ok := e.(EvDone); ok {
			return evs
		}
	}
	return evs
}

func TestAgentEndToEnd(t *testing.T) {
	cfg := config.Default()
	a, reqs := newAgent(t, []string{
		`not json`,
		`{"thought":"create","tool":"write_file","path":"hello.txt","content":"hello\n"}`,
		`{"thought":"fix","tool":"edit_file","path":"hello.txt","search":"hello","replace":"hello world"}`,
		`{"thought":"check","tool":"run_command","command":"cat hello.txt"}`,
		`{"thought":"done","tool":"finish","message":"Created hello.txt"}`,
	}, cfg)
	evs := drain(a, "make hello", Deny)

	done := evs[len(evs)-1].(EvDone)
	if done.Err != nil || !strings.HasPrefix(done.Summary, "Created hello.txt") {
		t.Fatalf("done = %+v", done)
	}
	b, _ := os.ReadFile(filepath.Join(a.WS.Root, "hello.txt"))
	if string(b) != "hello world\n" {
		t.Fatalf("file = %q", b)
	}
	var changes int
	var ranCat bool
	for _, e := range evs {
		switch e := e.(type) {
		case EvChange:
			changes++
		case EvToolResult:
			if e.Tool == ToolRun && strings.Contains(e.Output, "hello world") {
				ranCat = true
			}
		case EvApproval:
			t.Fatalf("unexpected approval: %s", e.Title)
		}
	}
	if changes != 2 || !ranCat {
		t.Fatalf("changes=%d ranCat=%v", changes, ranCat)
	}
	// The bad reply must have been reported back to the model.
	r := (*reqs)[1].Messages
	if !strings.Contains(r[len(r)-1].Content, "not valid JSON") {
		t.Fatalf("expected parse error feedback, got %q", r[len(r)-1].Content)
	}
	if len((*reqs)[0].Format) == 0 || (*reqs)[0].Options.NumCtx != 8192 {
		t.Fatal("schema/num_ctx not sent")
	}
	st, _ := journal.Load(a.Journal.Dir)
	if st.Unfinished || len(st.Changes) != 2 {
		t.Fatalf("journal state = %+v", st)
	}
	mem, _ := os.ReadFile(filepath.Join(a.WS.Root, ".coder", "memory.md"))
	if !strings.Contains(string(mem), "make hello → Created hello.txt") {
		t.Fatalf("memory = %q", mem)
	}
}

func TestAgentApprovalsAndSafety(t *testing.T) {
	cfg := config.Default()
	cfg.Approve.Edits = false
	a, reqs := newAgent(t, []string{
		`{"thought":"x","tool":"write_file","path":"a.txt","content":"x"}`,
		`{"thought":"x","tool":"run_command","command":"echo hi > b.txt"}`,
		`{"thought":"x","tool":"read_file","path":"../../etc/passwd"}`,
		`{"thought":"done","tool":"finish","message":"ok"}`,
	}, cfg)
	evs := drain(a, "t", Deny)
	approvals := 0
	for _, e := range evs {
		if _, ok := e.(EvApproval); ok {
			approvals++
		}
	}
	if approvals != 2 {
		t.Fatalf("approvals = %d, want 2 (write + chained command)", approvals)
	}
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(a.WS.Root, f)); err == nil {
			t.Fatalf("%s should not exist after deny", f)
		}
	}
	last := (*reqs)[3].Messages
	if !strings.Contains(last[len(last)-1].Content, "outside the project") {
		t.Fatalf("sandbox error not reported: %q", last[len(last)-1].Content)
	}
}

func TestCompaction(t *testing.T) {
	big := strings.Repeat("x", 12000)
	script := []string{}
	for i := 0; i < 6; i++ {
		script = append(script, fmt.Sprintf(`{"thought":"r","tool":"read_file","path":"big%d.txt"}`, i))
	}
	a, reqs := newAgent(t, script, config.Default())
	a.NumCtx = 4096
	for i := 0; i < 6; i++ {
		os.WriteFile(filepath.Join(a.WS.Root, fmt.Sprintf("big%d.txt", i)), []byte(big), 0o644)
	}
	drain(a, "t", Allow)
	found := false
	for _, r := range *reqs {
		size := 0
		for _, m := range r.Messages {
			size += len(m.Content)
		}
		if size > 4096*4 {
			t.Fatalf("prompt of %d bytes exceeds the context budget", size)
		}
		found = found || strings.Contains(fmt.Sprint(r.Messages), "omitted to save space")
	}
	if !found {
		t.Fatal("expected compacted stubs in prompt")
	}
}

func TestExplorerBriefAndReadOnly(t *testing.T) {
	a, reqs := newAgent(t, []string{
		// explorer: tries a forbidden write, then searches, then reports
		`{"thought":"x","tool":"write_file","path":"evil.txt","content":"x"}`,
		`{"thought":"find","tool":"search","pattern":"func Add"}`,
		`{"thought":"done","tool":"finish","message":"Add is in math.go line 3"}`,
		// coder
		`{"thought":"ask","tool":"explore","message":"who calls Add?"}`,
		`{"thought":"done","tool":"finish","message":"nobody"}`, // nested explorer
		`{"thought":"done","tool":"finish","message":"answered: math.go:3"}`,
	}, config.Default())
	a.Config.ExplorerModel = "research-model"
	os.WriteFile(filepath.Join(a.WS.Root, "math.go"), []byte("package m\n\nfunc Add(a, b int) int { return a + b }\n"), 0o644)
	for i := 0; i < 13; i++ { // too many files to attach whole, so the explorer runs
		os.WriteFile(filepath.Join(a.WS.Root, fmt.Sprintf("n%02d.txt", i)), []byte("x\n"), 0o644)
	}
	evs := drain(a, "speed up math.go", Allow) // a change task, so the explorer runs

	if d := evs[len(evs)-1].(EvDone); d.Err != nil || !strings.HasPrefix(d.Summary, "answered: math.go:3") {
		t.Fatalf("done = %+v", d)
	}
	if _, err := os.Stat(filepath.Join(a.WS.Root, "evil.txt")); err == nil {
		t.Fatal("explorer must not write files")
	}
	if (*reqs)[0].Model != "research-model" || (*reqs)[3].Model != a.Model || (*reqs)[4].Model != "research-model" {
		t.Fatalf("explorer and coder models were not routed independently")
	}
	// Explorer requests must only offer read-only tools.
	if s := string((*reqs)[0].Format); strings.Contains(s, "write_file") || !strings.Contains(s, "search") {
		t.Fatalf("explorer schema = %s", s)
	}
	// Coder's first prompt carries the brief but none of the explorer's raw tool output.
	coderFirst := (*reqs)[3].Messages
	user := coderFirst[len(coderFirst)-1].Content
	if !strings.Contains(user, "EXPLORER NOTES") || !strings.Contains(user, "math.go line 3") {
		t.Fatalf("brief missing: %q", user)
	}
	if strings.Contains(fmt.Sprint(coderFirst), "RESULT of search") {
		t.Fatal("explorer tool output leaked into coder context")
	}
	// Nested explore result returned to coder.
	last := (*reqs)[5].Messages
	if !strings.Contains(last[len(last)-1].Content, "nobody") {
		t.Fatalf("explore result = %q", last[len(last)-1].Content)
	}
	roles := map[string]bool{}
	for _, e := range evs {
		if s, ok := e.(EvStep); ok {
			roles[s.Role] = true
		}
	}
	if !roles["explorer"] || !roles["coder"] {
		t.Fatalf("roles seen = %v", roles)
	}
	// Explorer turns are not journaled (only coder conversation is resumable).
	st, _ := journal.Load(a.Journal.Dir)
	for _, m := range st.Messages {
		if strings.Contains(m.Content, "evil.txt") {
			t.Fatal("explorer messages should not be journaled")
		}
	}
}

func TestFalseFinishRejectedAndReadDedup(t *testing.T) {
	a, reqs := newAgent(t, []string{
		// coder (empty project, so no explorer)
		`{"thought":"r","tool":"list_dir","path":"."}`,
		`{"thought":"r","tool":"list_dir","path":"."}`,
		`{"thought":"lie","tool":"finish","message":"I fixed the bug"}`,
		`{"thought":"fix","tool":"write_file","path":"x.txt","content":"x"}`,
		`{"thought":"ok","tool":"finish","message":"Created x.txt"}`,
	}, config.Default())
	d := drain(a, "make x", Allow)[0:]
	if done := d[len(d)-1].(EvDone); !strings.HasPrefix(done.Summary, "Created x.txt") {
		t.Fatalf("done = %+v", done)
	}
	third := (*reqs)[2].Messages
	if !strings.Contains(third[len(third)-1].Content, "already listed") {
		t.Fatalf("dedup note missing: %q", third[len(third)-1].Content)
	}
	fourth := (*reqs)[3].Messages
	if !strings.Contains(fourth[len(fourth)-1].Content, "no file has been changed") {
		t.Fatalf("false finish not rejected: %q", fourth[len(fourth)-1].Content)
	}
	if _, err := os.Stat(filepath.Join(a.WS.Root, "x.txt")); err != nil {
		t.Fatal("x.txt not created")
	}
}

func TestHonestNoChangeFinishAccepted(t *testing.T) {
	a, _ := newAgent(t, []string{`{"thought":"q","tool":"finish","message":"2 + 2 is 4"}`}, config.Default())
	d := drain(a, "what is 2+2", Allow)
	if done := d[len(d)-1].(EvDone); !strings.HasPrefix(done.Summary, "2 + 2 is 4") {
		t.Fatalf("done = %+v", done)
	}
}

func TestParsePlan(t *testing.T) {
	got := parsePlan("- [x] read code\n- [ ] fix add\n3. write tests\n\n* [X] done too")
	want := []PlanItem{{"read code", true}, {"fix add", false}, {"write tests", false}, {"done too", true}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}
}

func TestPlanPinnedGuardedAndAsk(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"p","tool":"update_plan","content":"- [ ] create x\n- [ ] verify"}`,
		`{"thought":"q","tool":"ask_user","message":"What should x contain?"}`,
		`{"thought":"w","tool":"write_file","path":"x.txt","content":"hello"}`,
		`{"thought":"f","tool":"finish","message":"Created x.txt"}`, // rejected: open steps
		`{"thought":"p","tool":"update_plan","content":"- [x] create x\n- [x] verify"}`,
		`{"thought":"f","tool":"finish","message":"Created x.txt"}`,
	}, config.Default())
	ch := make(chan Event, 16)
	go a.Run(context.Background(), "make x", nil, ch)
	var plans int
	var done EvDone
	for e := range ch {
		switch e := e.(type) {
		case EvQuestion:
			if e.Text != "What should x contain?" {
				t.Fatalf("question = %q", e.Text)
			}
			e.Reply <- "hello"
		case EvPlan:
			plans++
		case EvDone:
			done = e
		}
		if done.Summary != "" || done.Err != nil {
			break
		}
	}
	if done.Err != nil || !strings.HasPrefix(done.Summary, "Created x.txt") || plans != 2 {
		t.Fatalf("done=%+v plans=%d", done, plans)
	}
	// Plan pinned as the last message of later requests.
	r2 := (*reqs)[1].Messages
	if !strings.HasPrefix(r2[len(r2)-1].Content, "CURRENT PLAN") || !strings.Contains(r2[len(r2)-1].Content, "- [ ] create x") {
		t.Fatalf("plan not pinned: %q", r2[len(r2)-1].Content)
	}
	if !strings.Contains(r2[len(r2)-2].Content, "RESULT of update_plan") {
		t.Fatalf("expected tool result before pinned plan")
	}
	r3 := (*reqs)[2].Messages
	if !strings.Contains(r3[len(r3)-2].Content, "The user answered: hello") {
		t.Fatalf("answer not passed: %q", r3[len(r3)-2].Content)
	}
	r5 := (*reqs)[4].Messages
	if !strings.Contains(r5[len(r5)-2].Content, "open steps") {
		t.Fatalf("open-steps guard missing: %q", r5[len(r5)-2].Content)
	}
	// Resume restores the plan.
	st, _ := journal.Load(a.Journal.Dir)
	if p := planFromHistory(st.Messages); len(p) != 2 || !p[0].Done {
		t.Fatalf("restored plan = %v", p)
	}
}

func TestAskInterrupted(t *testing.T) {
	a, _ := newAgent(t, []string{`{"thought":"q","tool":"ask_user","message":"?"}`}, config.Default())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan Event, 16)
	go a.Run(ctx, "t", nil, ch)
	for e := range ch {
		if _, ok := e.(EvQuestion); ok {
			cancel() // never answer
		}
		if d, ok := e.(EvDone); ok {
			if d.Err == nil {
				t.Fatal("expected interrupted error")
			}
			return
		}
	}
}

func TestParseLines(t *testing.T) {
	cases := map[string][2]int{"2": {2, 2}, "4-7": {4, 7}, " 3 to 5 ": {3, 5}, "insert 1": {1, 0}, "10:12": {10, 12}}
	for in, want := range cases {
		s, e, err := parseLines(in)
		if err != nil || s != want[0] || e != want[1] {
			t.Errorf("parseLines(%q) = %d,%d,%v want %v", in, s, e, err, want)
		}
	}
	for _, bad := range []string{"", "abc", "7-3", "1000000000000000"} {
		if _, _, err := parseLines(bad); err == nil {
			t.Errorf("parseLines(%q) should fail", bad)
		}
	}
}

func TestLineEditTool(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"x","tool":"edit_file","path":"c.py","lines":"2"}`,
		`{"thought":"x","tool":"edit_file","path":"c.py","lines":"2","replace":"    return a + b"}`,
		`{"thought":"r","tool":"read_file","path":"c.py"}`,
		`{"thought":"x","tool":"edit_file","path":"c.py","replace":"   1| def add(x, y):\n   2|     return x + y"}`,
		`{"thought":"f","tool":"finish","message":"Fixed add"}`,
	}, config.Default())
	a.WS.WriteFile("c.py", []byte("def add(a, b):\n    return a - b\n"))
	drain(a, "fix", Allow)
	b, _ := os.ReadFile(filepath.Join(a.WS.Root, "c.py"))
	if string(b) != "def add(x, y):\n    return x + y\n" {
		t.Fatalf("file = %q", b)
	}
	all := fmt.Sprint(*reqs)
	if !strings.Contains(all, "also needs") || !strings.Contains(all, "   2|     return a + b") {
		t.Fatal("expected missing-replace error and numbered read")
	}
}

func TestWriteFieldFallbackAndQuestionLimits(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"w","tool":"write_file","path":"t.py","replace":"print(1)\n"}`,
		`{"thought":"w","tool":"write_file","path":"u.py"}`,
		`{"thought":"q","tool":"ask_user","message":"same?"}`,
		`{"thought":"q","tool":"ask_user","message":"same?"}`,
		`{"thought":"f","tool":"finish","message":"Created t.py"}`,
	}, config.Default())
	asked := 0
	ch := make(chan Event, 16)
	go a.Run(context.Background(), "t", nil, ch)
	for e := range ch {
		if q, ok := e.(EvQuestion); ok {
			asked++
			q.Reply <- "yes"
		}
		if _, ok := e.(EvDone); ok {
			break
		}
	}
	if b, _ := os.ReadFile(filepath.Join(a.WS.Root, "t.py")); string(b) != "print(1)\n" {
		t.Fatalf("t.py = %q", b)
	}
	if _, err := os.Stat(filepath.Join(a.WS.Root, "u.py")); err == nil {
		t.Fatal("empty write should be rejected")
	}
	if asked != 1 || !strings.Contains(fmt.Sprint(*reqs), "already asked") {
		t.Fatalf("asked=%d; repeat question should be refused", asked)
	}
}

func TestReviewerRejectsThenApproves(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"w","tool":"write_file","path":"t.py","content":"x = 1\n"}`,
		`{"thought":"f","tool":"finish","message":"Done and tested"}`,
		`{"thought":"r","tool":"run_command","command":"cat t.py"}`,
		`{"thought":"f","tool":"finish","message":"Done and verified"}`,
	}, config.Default(), `{"problems":"no test was run","complete":false}`)
	evs := drain(a, "make t.py and test it", Allow)
	if d := evs[len(evs)-1].(EvDone); d.Err != nil || !strings.HasPrefix(d.Summary, "Done and verified") {
		t.Fatalf("done = %+v", d)
	}
	r := (*reqs)[2].Messages
	if !strings.Contains(r[len(r)-1].Content, "REVIEWER REJECTED your work: no test was run") {
		t.Fatalf("rejection not fed back: %q", r[len(r)-1].Content)
	}
	if a.lastRun == "" || !strings.Contains(a.lastRun, "$ cat t.py") {
		t.Fatalf("lastRun = %q", a.lastRun)
	}
}

func TestChangedLines(t *testing.T) {
	before := []byte("a\nb\nc\nd\ne\nf\ng\n")
	after := []byte("a\nb\nc\nX\ne\nf\ng\n")
	if from, to := changedLines(before, after); from != 2 || to != 6 {
		t.Fatalf("changed = %d-%d", from, to)
	}
	if _, to := changedLines(before, []byte("a\nb\nc\ne\nf\ng\n")); to != 0 {
		t.Fatal("pure deletion should report no lines")
	}
}

func TestSyntaxFeedbackAndGate(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"w","tool":"write_file","path":"c.json","content":"{\"a\": 1,}"}`,
		`{"thought":"f","tool":"finish","message":"Created c.json"}`,
		`{"thought":"w","tool":"write_file","path":"c.json","content":"{\"a\": 1}\n"}`,
		`{"thought":"f","tool":"finish","message":"Created c.json"}`,
	}, config.Default())
	evs := drain(a, "make c.json", Allow)
	if d := evs[len(evs)-1].(EvDone); d.Err != nil || !strings.HasPrefix(d.Summary, "Created c.json") {
		t.Fatalf("done = %+v", d)
	}
	all := fmt.Sprint(*reqs)
	if !strings.Contains(all, "SYNTAX ERROR in c.json") || !strings.Contains(all, "TESTER: syntax errors remain") || !strings.Contains(all, "Syntax check: OK") {
		t.Fatal("expected syntax feedback, gate rejection and OK")
	}
}

func TestEditShowsResult(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"x","tool":"edit_file","path":"c.py","lines":"2","replace":"    return a + b"}`,
		`{"thought":"f","tool":"finish","message":"Fixed add"}`,
	}, config.Default())
	a.WS.WriteFile("c.py", []byte("def add(a, b):\n    return a - b\n"))
	drain(a, "fix", Allow)
	if !strings.Contains(fmt.Sprint(*reqs), "Lines 1-2 now read:\n   1| def add(a, b):\n   2|     return a + b") {
		t.Fatal("edit result should show the edited lines")
	}
}

func TestPlaceholder(t *testing.T) {
	for _, s := range []string{"def f():\n    pass\n# ... rest of the code unchanged\n", "x()\n// ... existing code ...\n", "    ... remaining methods\n"} {
		if placeholder(s) == "" {
			t.Errorf("not detected: %q", s)
		}
	}
	for _, s := range []string{"def f(*args):\n    ...\n", "print('...')\n", "x = [1, 2, ...]  # other values\n"} {
		if p := placeholder(s); p != "" {
			t.Errorf("false positive %q in %q", p, s)
		}
	}
}

func TestInstallNeedsApproval(t *testing.T) {
	a := &Agent{Config: config.Default()}
	for _, c := range []string{"npm install left-pad", "pip install requests", "go get example.com/x", "npm i x"} {
		if a.commandAllowed(c) {
			t.Errorf("%q must ask first", c)
		}
	}
	for _, c := range []string{"go test ./...", "npm test", "python3 -m unittest"} {
		if !a.commandAllowed(c) {
			t.Errorf("%q should be allowed", c)
		}
	}
}

func TestRepeatRefused(t *testing.T) {
	run := `{"thought":"r","tool":"run_command","command":"ls"}`
	a, reqs := newAgent(t, []string{run, run, run, `{"thought":"f","tool":"finish","message":"listed"}`}, config.Default())
	drain(a, "run ls to list files", Allow)
	if !strings.Contains(fmt.Sprint(*reqs), "it was not run again") {
		t.Fatal("third identical call should be refused")
	}
}

func TestInsertIntent(t *testing.T) {
	src := []byte("function a() {}\n\nmodule.exports = { a };\n")
	fn := "function b(x) {\n  return x;\n}"
	if line, ok := insertIntent(src, 3, fn); !ok || line != "module.exports = { a };" {
		t.Fatal("new function over the exports line should insert")
	}
	if _, ok := insertIntent(src, 1, fn); ok {
		t.Fatal("replacing a definition is a real replace")
	}
	if _, ok := insertIntent(src, 3, "module.exports = {\n  a,\n  b,\n};"); ok {
		t.Fatal("non-definition block is a real replace")
	}
	if _, ok := insertIntent([]byte("def f(a):\n    return a - b\n"), 2, "if a < 0:\n    raise ValueError\nreturn a + b"); ok {
		t.Fatal("ordinary multi-line replacement must stay a replace")
	}
}

func TestCycleDetected(t *testing.T) {
	if cycle([]string{"a", "b", "a", "b", "a", "b"}) != 2 || cycle([]string{"a", "b", "c", "a", "b", "c", "a", "b", "c"}) != 3 {
		t.Fatal("cycles not found")
	}
	if cycle([]string{"a", "b", "a", "b", "a", "c"}) != 0 || cycle([]string{"a", "a", "a"}) != 0 {
		t.Fatal("false cycle")
	}
	plan := `{"thought":"p","tool":"update_plan","content":"- [x] a"}`
	run := `{"thought":"r","tool":"run_command","command":"ls"}`
	a, reqs := newAgent(t, []string{plan, run, plan, run, plan, run, `{"thought":"f","tool":"finish","message":"listed"}`}, config.Default())
	drain(a, "run ls to list files", Allow)
	if !strings.Contains(fmt.Sprint(*reqs), "repeated the same 2 steps") {
		t.Fatal("expected cycle warning")
	}
}

func TestPlanTickNeedsEvidence(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"p","tool":"update_plan","content":"- [ ] add slugify\n- [ ] run tests"}`,
		`{"thought":"p","tool":"update_plan","content":"- [x] add slugify\n- [x] run tests"}`, // nothing done yet
		`{"thought":"w","tool":"write_file","path":"s.js","content":"function slugify(t) { return t; }\n"}`,
		`{"thought":"p","tool":"update_plan","content":"- [x] add slugify\n- [ ] run tests"}`,
		`{"thought":"f","tool":"finish","message":"Added slugify; tests not run"}`,
		`{"thought":"p","tool":"update_plan","content":"- [x] add slugify\n- [x] run tests"}`, // still no command
		`{"thought":"f","tool":"finish","message":"Added slugify"}`,
	}, config.Default())
	drain(a, "add slugify", Allow)
	all := fmt.Sprint(*reqs)
	if !strings.Contains(all, "not marked done because nothing was changed or run since your last plan update: add slugify; run tests") {
		t.Fatal("unbacked ticks should be refused")
	}
	if a.plan[0].Done != true {
		t.Fatalf("backed tick should stick: %+v", a.plan)
	}
}

func TestStallStops(t *testing.T) {
	script := []string{`{"thought":"w","tool":"write_file","path":"a.py","content":"x = 1\n"}`}
	for i := 0; i < 20; i++ {
		script = append(script, fmt.Sprintf(`{"thought":"r","tool":"search","pattern":"x%d"}`, i))
	}
	a, reqs := newAgent(t, script, config.Default())
	evs := drain(a, "add x", Allow)
	d := evs[len(evs)-1].(EvDone)
	if d.Err == nil || !strings.Contains(d.Err.Error(), "no progress") {
		t.Fatalf("done = %+v", d)
	}
	if !strings.Contains(fmt.Sprint(*reqs), "steps without changing any file") {
		t.Fatal("expected stall warning first")
	}
}

func TestRenameGate(t *testing.T) {
	for task, want := range map[string]string{
		"rename the function get_user to fetch_user everywhere": "get_user>fetch_user",
		"Rename `OldName` to `NewName`":                         "OldName>NewName",
		"fix the bug":                                           "",
	} {
		got := ""
		if m := reRename.FindStringSubmatch(task); m != nil {
			got = m[1] + ">" + m[2]
		}
		if got != want {
			t.Errorf("%q: got %q want %q", task, got, want)
		}
	}
	a, reqs := newAgent(t, []string{
		`{"thought":"e","tool":"edit_file","path":"u.py","lines":"1","replace":"def fetch_user(): pass"}`,
		`{"thought":"f","tool":"finish","message":"Renamed"}`,
		`{"thought":"e","tool":"edit_file","path":"app.py","lines":"1-2","replace":"from u import fetch_user\nfetch_user()"}`,
		`{"thought":"f","tool":"finish","message":"Renamed"}`,
	}, config.Default())
	a.WS.WriteFile("u.py", []byte("def get_user(): pass\n"))
	a.WS.WriteFile("app.py", []byte("from u import get_user\nget_user()\n"))
	evs := drain(a, "rename get_user to fetch_user", Allow)
	if d := evs[len(evs)-1].(EvDone); d.Err != nil {
		t.Fatal(d.Err)
	}
	if !strings.Contains(fmt.Sprint(*reqs), "the rename is not complete") {
		t.Fatal("expected rename gate rejection")
	}
}

func TestOffByOne(t *testing.T) {
	src := []byte("def add(a, b):\n    return a - b\n\n\ndef mul(a, b):\n    return a * b\n")
	if n, ok := offByOne(src, 1, "    return a + b"); !ok || n != 2 {
		t.Fatalf("got %d %v", n, ok)
	}
	if _, ok := offByOne(src, 2, "    return a + b"); ok {
		t.Fatal("correct target must not move")
	}
	if _, ok := offByOne(src, 1, "def add(a, b, c):"); ok {
		t.Fatal("similar to its own line: keep")
	}
}

func TestGoImportsFixedOnWrite(t *testing.T) {
	a, _ := newAgent(t, []string{
		`{"thought":"e","tool":"edit_file","path":"s.go","lines":"append","replace":"import \"unicode/utf8\"\n\nfunc N(s string) int {\n    return utf8.RuneCountInString(s)\n}"}`,
		`{"thought":"f","tool":"finish","message":"Added N"}`,
	}, config.Default())
	a.WS.WriteFile("s.go", []byte("package s\n\nimport \"strings\"\n\nfunc U(s string) string { return strings.ToUpper(s) }\n"))
	drain(a, "add N", Allow)
	got := string(a.WS.Current("s.go"))
	if !strings.Contains(got, "import (\n\t\"strings\"\n\t\"unicode/utf8\"\n)") || !strings.Contains(got, "\n\treturn utf8") {
		t.Fatalf("s.go =\n%s", got)
	}
}

func TestRedefinition(t *testing.T) {
	py := []byte("class T:\n    def test_a(self):\n        pass\n\n    def test_b(self):\n        pass\n")
	if s, e, ok := redefinition(py, 4, 4, "    def test_a(self):\n        x = 1\n        assert x"); !ok || s != 2 || e != 3 {
		t.Fatalf("python: %d-%d %v", s, e, ok)
	}
	if _, _, ok := redefinition(py, 2, 3, "    def test_a(self):\n        x = 1"); ok {
		t.Fatal("editing the definition itself is fine")
	}
	js := []byte("function a() {\n  return 1;\n}\n\nmodule.exports = { a };\n")
	if s, e, ok := redefinition(js, 5, 5, "function a() {\n  return 2;\n}"); !ok || s != 1 || e != 3 {
		t.Fatalf("js: %d-%d %v", s, e, ok)
	}
	if _, _, ok := redefinition(js, 5, 5, "function b() {\n  return 2;\n}"); ok {
		t.Fatal("new name is not a redefinition")
	}
}

func TestFindSymbolAndIndexPersistence(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"f","tool":"find_symbol","pattern":"parse_age"}`, // explorer
		`{"thought":"d","tool":"finish","message":"parse_age is in pkg/forms.py"}`,
		`{"thought":"e","tool":"edit_file","path":"pkg/forms.py","lines":"append","replace":"def parse_name(v):\n    return v.strip()"}`,
		`{"thought":"f","tool":"find_symbol","pattern":"parse_name"}`,
		`{"thought":"d","tool":"finish","message":"Added parse_name"}`,
	}, config.Default())
	for i := 0; i < 13; i++ { // big enough that the explorer runs
		a.WS.WriteFile(fmt.Sprintf("n%02d.txt", i), []byte("x\n"))
	}
	a.WS.WriteFile("pkg/forms.py", []byte("def parse_age(value):\n    return int(value)\n"))
	drain(a, "add parse_name next to parse_age", Allow)
	all := fmt.Sprint(*reqs)
	if !strings.Contains(all, "DEFINITIONS NAMED IN THE TASK") || !strings.Contains(all, "pkg/forms.py:1 func parse_age") {
		t.Fatal("expected relevant symbols in the briefing")
	}
	if !strings.Contains(all, "pkg/forms.py:5 func parse_name") {
		t.Fatal("index should reflect the agent's own edit")
	}
	if _, err := os.Stat(filepath.Join(a.WS.Root, ".coder", "index.json")); err != nil {
		t.Fatal("index not saved")
	}
	if gi, _ := os.ReadFile(filepath.Join(a.WS.Root, ".coder", ".gitignore")); !strings.Contains(string(gi), "index.json") {
		t.Fatalf("index.json not git-ignored: %q", gi)
	}
}

func TestMentionsAndFollowUp(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"d","tool":"finish","message":"done"}`, // explorer, task 1
		`{"thought":"w","tool":"write_file","path":"pkg/b.py","content":"y = 2\n"}`,
		`{"thought":"d","tool":"finish","message":"Created pkg/b.py"}`,
		`{"thought":"d","tool":"finish","message":"done"}`, // explorer, task 2
		`{"thought":"d","tool":"finish","message":"b.py sets y to 2"}`,
	}, config.Default())
	for i := 0; i < 13; i++ {
		a.WS.WriteFile(fmt.Sprintf("n%02d.txt", i), []byte("x\n"))
	}
	a.WS.WriteFile("pkg/a.py", []byte("x = 1\n"))
	drain(a, "create pkg/b.py like @pkg/a.py.", Allow)
	all := fmt.Sprint(*reqs)
	if !strings.Contains(all, "FILES THE USER POINTED TO") || !strings.Contains(all, "<<<FILE pkg/a.py") {
		t.Fatal("mentioned file not attached")
	}
	n := len(*reqs)
	drain(a, "what does it set?", Allow)
	second := fmt.Sprint((*reqs)[n:])
	if !strings.Contains(second, "PREVIOUS TASK (this session): create pkg/b.py") || !strings.Contains(second, "FILES IT CHANGED: pkg/b.py") {
		t.Fatal("follow-up context missing")
	}
}

func TestHygieneGate(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"w","tool":"write_file","path":"util.py","content":"def f():\n    return 1\n"}`,
		`{"thought":"w","tool":"write_file","path":"CHANGES.md","content":"Added f.\n"}`,
		`{"thought":"f","tool":"finish","message":"Added f"}`,
		`{"thought":"d","tool":"delete_file","path":"CHANGES.md"}`,
		`{"thought":"f","tool":"finish","message":"Added f"}`,
	}, config.Default())
	a.Config.Approve.Deletes = true
	evs := drain(a, "add a function f to util.py", Allow)
	if d := evs[len(evs)-1].(EvDone); d.Err != nil || !strings.HasPrefix(d.Summary, "Added f") {
		t.Fatalf("done = %+v", d)
	}
	if !strings.Contains(fmt.Sprint(*reqs), "CHANGES.md: a documentation file the task did not ask for") {
		t.Fatal("expected hygiene rejection")
	}
	if a.WS.Current("CHANGES.md") != nil {
		t.Fatal("CHANGES.md should be deleted")
	}
}

func TestPartialThought(t *testing.T) {
	if th, w := partialThought(`{"thought":"the add fun`); th != "the add fun" || w {
		t.Fatal(th, w)
	}
	if th, w := partialThought(`{"thought":"say \"hi\"", "tool":"edit_file","replace":"x`); th != `say "hi"` || !w {
		t.Fatal(th, w)
	}
	if th, _ := partialThought(`{"too`); th != "" {
		t.Fatal(th)
	}
}

func TestOffByOneDocstring(t *testing.T) {
	src := []byte("def apply_discount(amount, percent):\n    \"\"\"Reduce amount by percent (0-100).\"\"\"\n    return amount - amount * percent\n")
	if n, ok := offByOne(src, 2, "    return amount * (1 - percent / 100)"); !ok || n != 3 {
		t.Fatalf("got %d %v", n, ok)
	}
	if _, ok := offByOne(src, 2, `    """Reduce amount by a percentage."""`); ok {
		t.Fatal("rewriting the docstring itself is fine")
	}
}

func TestNewTestsMustRun(t *testing.T) {
	a := &Agent{}
	a.taskDiffs = []string{"--- a/t.py\n+++ b/t.py\n@@ -1 +1,3 @@\n+    def test_apply_discount(self):\n+        pass\n"}
	out := "test_subtotal (tests.TestPricing.test_subtotal) ... ok\nRan 1 test\nOK"
	if got := a.testsNotRun(out); len(got) != 1 || got[0] != "test_apply_discount" {
		t.Fatalf("got %v", got)
	}
	if got := a.testsNotRun(out + "\ntest_apply_discount (tests.TestPricing.test_apply_discount) ... ok"); len(got) != 0 {
		t.Fatalf("got %v", got)
	}
}

func TestOffByOneDefinitionHeader(t *testing.T) {
	src := []byte("def apply_discount(amount, percent):\n    return amount - amount * percent\n")
	if n, ok := offByOne(src, 1, "    return amount * (1 - percent / 100)"); !ok || n != 2 {
		t.Fatalf("got %d %v", n, ok)
	}
}

func TestPlacePython(t *testing.T) {
	src := []byte("import unittest\n\nfrom shop.pricing import subtotal\n\n\nclass TestPricing(unittest.TestCase):\n    def test_subtotal(self):\n        self.assertEqual(subtotal([]), 0)\n\n\nif __name__ == \"__main__\":\n    unittest.main()\n")
	repl := "import unittest\nfrom shop.pricing import apply_discount\n\nclass TestPricing(unittest.TestCase):\n        def test_apply_discount(self):\n            self.assertEqual(apply_discount(200, 10), 180)\n"
	got, note, ok := placePython(src, 13, repl)
	want := "import unittest\n\nfrom shop.pricing import subtotal\nfrom shop.pricing import apply_discount\n\n\nclass TestPricing(unittest.TestCase):\n    def test_subtotal(self):\n        self.assertEqual(subtotal([]), 0)\n\n    def test_apply_discount(self):\n        self.assertEqual(apply_discount(200, 10), 180)\n\n\nif __name__ == \"__main__\":\n    unittest.main()\n"
	if !ok || string(got) != want {
		t.Fatalf("got (%s):\n%s", note, got)
	}
	// Edits above the __main__ block are left alone.
	if _, _, ok := placePython(src, 8, "        self.assertEqual(subtotal([1]), 1)"); ok {
		t.Fatal("normal edit should not be rewritten")
	}
	// A plain function appended after the guard goes above it.
	got, _, _ = placePython(src, 13, "def helper():\n    return 1")
	if !strings.Contains(string(got), "def helper():\n    return 1\n\n\nif __name__") {
		t.Fatalf("top-level placement:\n%s", got)
	}
}

func TestRewriteMustNotDropCode(t *testing.T) {
	before := []byte("class T:\n    def test_a(self): pass\n    def test_b(self): pass\n")
	if got := lostDefinitions(before, []byte("class T:\n    def test_c(self): pass\n")); fmt.Sprint(got) != "[test_a test_b]" {
		t.Fatal(got)
	}
	a, reqs := newAgent(t, []string{
		`{"thought":"w","tool":"write_file","path":"t.py","content":"class T:\n    def test_c(self): pass\n"}`,
		`{"thought":"d","tool":"finish","message":"no change after all"}`,
	}, config.Default())
	a.WS.WriteFile("t.py", before)
	drain(a, "add a test", Allow)
	if !strings.Contains(fmt.Sprint(*reqs), "would delete existing code the task did not ask to remove: test_a, test_b") {
		t.Fatal("rewrite dropping tests should be refused")
	}
	if string(a.WS.Current("t.py")) != string(before) {
		t.Fatal("file must be unchanged")
	}
}

func TestPlacePythonDef(t *testing.T) {
	src := []byte("class T(unittest.TestCase):\n    def test_a(self):\n        self.assertEqual(1, 1)\n\n    def test_b(self):\n        self.assertEqual(2, 2)\n\n\nif __name__ == \"__main__\":\n    unittest.main()\n")
	got, note, ok := placePythonDef(src, 3, 3, "        def test_new(self):\n            self.assertEqual(3, 3)")
	want := "class T(unittest.TestCase):\n    def test_a(self):\n        self.assertEqual(1, 1)\n\n    def test_new(self):\n        self.assertEqual(3, 3)\n\n    def test_b(self):\n        self.assertEqual(2, 2)\n\n\nif __name__ == \"__main__\":\n    unittest.main()\n"
	if !ok || string(got) != want {
		t.Fatalf("got (%s):\n%s", note, got)
	}
	if _, _, ok := placePythonDef(src, 4, 4, "    def test_c(self):\n        pass"); ok {
		t.Fatal("class-level insert is already right")
	}
}

func TestReportAndReadOnly(t *testing.T) {
	got := report("Fixed add in calc.py.", Action{NotDone: "none", Unsure: "whether negatives matter", Next: "add tests for negatives"}, []string{"`go test ./...` passed"})
	want := "Fixed add in calc.py.\n\n**Checked:** `go test ./...` passed\n\n**Unsure about:** whether negatives matter\n\n**Next:** add tests for negatives"
	if got != want {
		t.Fatalf("report = %q", got)
	}
	for task, ro := range map[string]bool{
		"explain the cart module, don't change any files": true,
		"just explain how pricing works":                  true,
		"review this code without modifying it":           true,
		"fix the bug in cart.py":                          false,
		"why does the total change after a refresh?":      false,
	} {
		if readOnlyTask(task) != ro {
			t.Errorf("readOnlyTask(%q) = %v", task, !ro)
		}
	}
	// In read-only mode the coder cannot edit, even if it tries.
	a, reqs := newAgent(t, []string{
		`{"thought":"e","tool":"edit_file","path":"c.py","lines":"1","replace":"x = 2"}`,
		`{"thought":"d","tool":"finish","message":"c.py sets x to 1 (line 1).","not_done":"none","unsure":"none","next":"none"}`,
		`{"thought":"d","tool":"finish","message":"c.py sets x to 1 (line 1).","not_done":"none","unsure":"none","next":"document x"}`,
	}, config.Default())
	a.WS.WriteFile("c.py", []byte("x = 1\n"))
	evs := drain(a, "what does c.py set? don't change any files", Allow)
	if string(a.WS.Current("c.py")) != "x = 1\n" {
		t.Fatal("read-only task changed a file")
	}
	if d := evs[len(evs)-1].(EvDone); !strings.HasPrefix(d.Summary, "c.py sets x to 1 (line 1).") {
		t.Fatalf("done = %+v", d)
	}
	first := (*reqs)[0]
	if strings.Contains(string(first.Format), `"edit_file"`) || !strings.Contains(fmt.Sprint(first.Messages), "NOT to change any files") {
		t.Fatal("read-only schema/instruction missing")
	}
}

func TestAnswersMustCite(t *testing.T) {
	if cites("It is applied correctly.") || cites("see `apply_discount` in `shop/pricing.py`") || !cites("See shop/pricing.py:13") || !cites("`return amount * (1 - percent / 100)` does it") {
		t.Fatal("citation detection")
	}
	a, reqs := newAgent(t, []string{
		`{"thought":"d","tool":"finish","message":"It works fine.","not_done":"none","unsure":"none","next":"nothing"}`,
		`{"thought":"d","tool":"finish","message":"c.py:1 sets x = 1.","not_done":"none","unsure":"none","next":"document x"}`,
	}, config.Default())
	a.WS.WriteFile("c.py", []byte("x = 1\n"))
	evs := drain(a, "what does c.py set?", Allow)
	if d := evs[len(evs)-1].(EvDone); !strings.HasPrefix(d.Summary, "c.py:1 sets x = 1.") {
		t.Fatalf("done = %+v", d)
	}
	if !strings.Contains(fmt.Sprint(*reqs), "Your answer has no evidence") {
		t.Fatal("uncited answer should be sent back")
	}
}

func TestCommandCannotChangeCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	a, reqs := newAgent(t, []string{
		`{"thought":"r","tool":"run_command","command":"echo 'x = 2' > c.py; echo hacked"}`,
		`{"thought":"d","tool":"finish","message":"ran it"}`,
	}, config.Default())
	a.WS.WriteFile("c.py", []byte("x = 1\n"))
	drain(a, "run the script", Allow)
	if got := string(a.WS.Current("c.py")); got != "x = 1\n" {
		t.Fatalf("c.py = %q, the guard should have restored it", got)
	}
	if !strings.Contains(fmt.Sprint(*reqs), "c.py (changed); those files were restored") {
		t.Fatal("model should be told the change was undone")
	}
}

func TestBackgroundJobAndCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	old := autoBackground
	autoBackground = 300 * time.Millisecond
	defer func() { autoBackground = old }()
	a, reqs := newAgent(t, []string{
		`{"thought":"r","tool":"run_command","command":"sleep 1; echo finished-ok"}`,
		`{"thought":"d","tool":"finish","message":"started"}`, // reminded: job still running
		`{"thought":"w","tool":"check_job","message":"job 1"}`,
		`{"thought":"d","tool":"finish","message":"the job printed finished-ok"}`,
	}, config.Default())
	a.Config.Approve.Commands = true
	evs := drain(a, "run the slow thing", Allow)
	all := fmt.Sprint(*reqs)
	for _, want := range []string{"continues in the background as job 1", "Still running in the background: job 1", "job 1 (sleep 1; echo finished-ok) finished", "finished-ok"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q", want)
		}
	}
	if d := evs[len(evs)-1].(EvDone); d.Err != nil {
		t.Fatal(d.Err)
	}
	if jobs := a.Jobs(); len(jobs) != 1 || jobs[0].Running {
		t.Fatalf("jobs = %+v", jobs)
	}
	if b, err := os.ReadFile(a.Jobs()[0].InfoPath); err != nil || !strings.Contains(string(b), "exit 0") {
		t.Fatalf("progress file: %s %v", b, err)
	}
}

func TestClassify(t *testing.T) {
	a, _ := newAgent(t, nil, config.Default())
	a.WS.WriteFile("shop/cart.py", []byte("def cart_total(items):\n    return 0\n"))
	a.refreshIndex(make(chan Event, 8))
	for task, want := range map[string]taskMode{
		"what is a goroutine?":                              modeGeneral,
		"explain the difference between a list and a tuple": modeGeneral,
		"how does cart_total work?":                         modeQuestion,
		"how is the total calculated?":                      modeQuestion,
		"what does cart.py do?":                             modeQuestion,
		"is there a bug in this code?":                      modeQuestion,
		"explain @shop/cart.py":                             modeQuestion,
		"can you explain what cart.py updates?":             modeQuestion,
		"please show how cart.py creates the total":         modeQuestion,
		"I want to know why cart.py changes the total":      modeQuestion,
		"review cart.py":                                    modeQuestion,
		"can you help me fix cart.py?":                      modeChange,
		"can you please update cart.py?":                    modeChange,
		"fix cart_total":                                    modeChange,
		"can you add a discount to cart_total?":             modeChange,
		"please write tests for the cart":                   modeChange,
		"the total is wrong when quantity is 0":             modeChange,
		"review cart.py, don't change any files":            modeQuestion,
	} {
		if got := a.classify(task); got != want {
			t.Errorf("classify(%q) = %v, want %v", task, got, want)
		}
	}
}

func TestGeneralQuestionUsesNoTools(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"a","tool":"finish","message":"A goroutine is a lightweight thread managed by the Go runtime."}`,
	}, config.Default())
	for i := 0; i < 13; i++ {
		a.WS.WriteFile(fmt.Sprintf("n%02d.txt", i), []byte("x\n"))
	}
	evs := drain(a, "what is a goroutine?", Allow)
	if d := evs[len(evs)-1].(EvDone); !strings.HasPrefix(d.Summary, "A goroutine is") {
		t.Fatalf("done = %+v", d)
	}
	if len(*reqs) != 1 {
		t.Fatalf("a general question should take one model call, took %d", len(*reqs))
	}
	if f := string((*reqs)[0].Format); strings.Contains(f, `"read_file"`) || !strings.Contains(f, `"finish"`) {
		t.Fatalf("only finish should be offered: %s", f)
	}
}

func TestProjectQuestionIsReadOnlyAndLean(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"r","tool":"read_file","path":"shop/cart.py"}`,
		`{"thought":"a","tool":"finish","message":"cart_total returns 0 (shop/cart.py:2)."}`,
	}, config.Default())
	for i := 0; i < 13; i++ {
		a.WS.WriteFile(fmt.Sprintf("n%02d.txt", i), []byte("x\n"))
	}
	a.WS.WriteFile("shop/cart.py", []byte("def cart_total(items):\n    return 0\n"))
	evs := drain(a, "how does cart_total work?", Allow)
	if d := evs[len(evs)-1].(EvDone); !strings.HasPrefix(d.Summary, "cart_total returns 0") {
		t.Fatalf("done = %+v", d)
	}
	f := string((*reqs)[0].Format)
	for _, banned := range []string{`"edit_file"`, `"write_file"`, `"run_command"`, `"explore"`} {
		if strings.Contains(f, banned) {
			t.Errorf("%s should not be offered for a project question", banned)
		}
	}
	if strings.Contains(fmt.Sprint((*reqs)[0].Messages), "EXPLORER NOTES") {
		t.Error("questions should skip the explorer")
	}
}

func TestParseOptions(t *testing.T) {
	got := ParseOptions("- SQLite — no server to run, fine for one user\n2. PostgreSQL: scales and supports concurrent writes\n* JSON files - simplest, but no queries")
	if len(got) != 3 || got[0].Label != "SQLite" || !got[0].Recommended || got[1].Why != "scales and supports concurrent writes" || got[2].Label != "JSON files" {
		t.Fatalf("got %+v", got)
	}
	got = ParseOptions("keep it — safest\nremove it (recommended) — unused since v2")
	if got[0].Recommended || !got[1].Recommended || got[1].Label != "remove it" {
		t.Fatalf("explicit recommendation: %+v", got)
	}
	if ParseOptions("none") != nil {
		t.Fatal(`"none" means an open question`)
	}
	if got := ParseOptions("SQLite — built in\nNone — I don't have a preference\nOther"); len(got) != 1 || got[0].Label != "SQLite" || !got[0].Recommended {
		t.Fatalf("filler options should be dropped: %+v", got)
	}
}

func TestSuggestCommand(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"s","tool":"suggest_command","command":"sudo make install","message":"needs root to write /usr/local"}`,
		`{"thought":"d","tool":"finish","message":"installed","not_done":"none","unsure":"none","next":"run coder -version"}`,
	}, config.Default())
	ch := make(chan Event, 16)
	go a.Run(context.Background(), "install it system-wide", nil, ch)
	for e := range ch {
		if s, ok := e.(EvSuggest); ok {
			if s.Command != "sudo make install" || !strings.Contains(s.Why, "root") {
				t.Fatalf("suggest = %+v", s)
			}
			s.Reply <- SuggestResult{Ran: true, Command: s.Command, Code: 0, Output: "installed to /usr/local/bin"}
		}
		if _, ok := e.(EvDone); ok {
			break
		}
	}
	if !strings.Contains(fmt.Sprint(*reqs), "The user ran: sudo make install\nexit code 0\ninstalled to /usr/local/bin") {
		t.Fatal("the command's output should go back to the coder")
	}
}

func TestQuestionReadingBudget(t *testing.T) {
	script := []string{}
	for i := 0; i < 8; i++ { // alternate two files forever, as the model did
		script = append(script, fmt.Sprintf(`{"thought":"r","tool":"read_file","path":"%s"}`, []string{"a.go", "b.go"}[i%2]))
	}
	script = append(script, `{"thought":"d","tool":"finish","message":"a.go:1 and b.go:1 define packages."}`)
	a, reqs := newAgent(t, script, config.Default())
	for i := 0; i < 13; i++ {
		a.WS.WriteFile(fmt.Sprintf("n%02d.txt", i), []byte("x\n"))
	}
	a.WS.WriteFile("a.go", []byte("package a\n"))
	a.WS.WriteFile("b.go", []byte("package b\n"))
	evs := drain(a, "what do a.go and b.go contain?", Allow)
	if d := evs[len(evs)-1].(EvDone); d.Err != nil {
		t.Fatal(d.Err)
	}
	// Re-reading a file it already has ends the lookups even before the
	// budget runs out: from then on only finish is offered.
	var forced int
	for i, r := range *reqs {
		if !strings.Contains(string(r.Format), `"read_file"`) {
			forced = i
			break
		}
	}
	if forced == 0 || forced > 7 {
		t.Fatalf("budget not enforced (forced at request %d of %d)", forced, len(*reqs))
	}
}

func TestProjectQuestionCanClarifyWithoutEditing(t *testing.T) {
	cfg := config.Default()
	cfg.NoReview = true
	a, _ := newAgent(t, []string{
		`{"thought":"two limits","tool":"ask_user","message":"Which retry limit do you mean?"}`,
		`{"thought":"answer","tool":"finish","message":"The upload retry limit is 3 (settings.py:2)."}`,
	}, cfg)
	a.WS.WriteFile("settings.py", []byte("download_retries = 5\nupload_retries = 3\n"))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events := make(chan Event, 16)
	go a.Run(ctx, "what is the retry limit in settings.py?", nil, events)
	asked := false
	for {
		select {
		case event := <-events:
			switch e := event.(type) {
			case EvQuestion:
				asked = true
				if e.Automatic {
					t.Error("a task clarification must be answered by the user")
				}
				e.Reply <- "The upload retry limit."
			case EvDone:
				if !asked || e.Err != nil || !strings.Contains(e.Summary, "upload retry limit is 3") || a.changeCount != 0 {
					t.Fatalf("asked=%v, changes=%d, done=%+v", asked, a.changeCount, e)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
