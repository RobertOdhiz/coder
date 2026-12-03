package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/RobertOdhiz/coder/internal/config"
)

// bigProject has enough files that questions do not get the whole project.
func bigProject(a *Agent) {
	for i := 0; i < 14; i++ {
		a.WS.WriteFile(fmt.Sprintf("docs/n%02d.txt", i), []byte("x\n"))
	}
	a.WS.WriteFile("cmd/app/main.go", []byte("// Command app serves the shop.\npackage main\n\nfunc main() {}\n"))
	a.WS.WriteFile("internal/cart/cart.go", []byte("// Package cart holds the basket.\npackage cart\n\nfunc Total() int { return 1 }\n"))
	a.WS.WriteFile("internal/cart/tax.go", []byte("package cart\n\nfunc Tax() int { return 2 }\n"))
}

func TestCheckerGuardsLookups(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"r","tool":"read_file","path":"cmd/app/agent.go"}`,
		`{"thought":"r","tool":"read_file","path":"internal/cart/cart.go"}`,
		`{"thought":"r","tool":"read_file","path":"internal/cart/cart.go"}`,
		"{\"thought\":\"d\",\"tool\":\"finish\",\"message\":\"Total is in `internal/cart/cart.go:4`.\"}",
	}, config.Default())
	bigProject(a)
	evs := drain(a, "where is the cart total computed?", Allow)
	if d := evs[len(evs)-1].(EvDone); d.Err != nil {
		t.Fatal(d.Err)
	}
	last := func(i int) string { m := (*reqs)[i].Messages; return m[len(m)-1].Content }
	if got := last(1); !strings.Contains(got, "does not exist") || !strings.Contains(got, "cmd/app/main.go") {
		t.Fatalf("missing path should suggest real ones: %q", got)
	}
	if got := last(3); !strings.Contains(got, "already read internal/cart/cart.go") || !strings.Contains(got, "func Total") || !strings.Contains(got, "internal/cart/tax.go") {
		t.Fatalf("re-read should summarise and point to unread files: %q", got)
	}
	if got := last(3); !strings.Contains(got, "THE CODE YOU ALREADY READ") || !strings.Contains(got, "   4| func Total") {
		t.Fatalf("a question that re-reads should get the code back: %q", got)
	}
	if f := string((*reqs)[3].Format); strings.Contains(f, "read_file") || !strings.Contains(f, "finish") {
		t.Fatalf("after a repeated read only finish should be offered: %s", f)
	}
	if !strings.Contains(last(0), "PROJECT LAYOUT") {
		t.Fatal("the briefing should include the layout")
	}
	var checker bool
	for _, e := range evs {
		if s, ok := e.(EvStep); ok && s.Role == checkerName {
			checker = true
		}
	}
	if !checker {
		t.Fatal("checker steps should be shown")
	}
}

func TestCitationProblems(t *testing.T) {
	a, _ := newAgent(t, nil, config.Default())
	bigProject(a)
	p := a.citationProblems("See `internal/cart/cart.go:4`, `cmd/app/agent.go` and internal/cart/tax.go:99, e.g. main.go.")
	got := strings.Join(p, " | ")
	if !strings.Contains(got, "cmd/app/agent.go does not exist") || !strings.Contains(got, "tax.go:99 is past the end") || strings.Contains(got, "cart.go:4") || strings.Contains(got, "e.g") {
		t.Fatalf("problems = %q", got)
	}
}

func TestCheckerRejectsUnsupportedAnswer(t *testing.T) {
	a, reqs := newAgent(t, []string{
		`{"thought":"r","tool":"read_file","path":"internal/cart/cart.go"}`,
		"{\"thought\":\"d\",\"tool\":\"finish\",\"message\":\"Tax is added in `internal/cart/cart.go:4`.\"}",
		`{"thought":"r","tool":"read_file","path":"internal/cart/tax.go"}`,
		"{\"thought\":\"d\",\"tool\":\"finish\",\"message\":\"Tax is computed by `Tax` in `internal/cart/tax.go:3`.\"}",
	}, config.Default(), `{"answers_question":true,"unsupported":"cart.go does not add tax","ok":false}`)
	a.Config.ReviewModel = "independent-reviewer"
	bigProject(a)
	evs := drain(a, "where is tax computed?", Allow)
	d := evs[len(evs)-1].(EvDone)
	if d.Err != nil || !strings.Contains(d.Summary, "tax.go:3") {
		t.Fatalf("done = %+v", d)
	}
	var sawCheck, sawIndependent bool
	for _, r := range *reqs {
		if r.Model == "independent-reviewer" && strings.Contains(string(r.Format), "answers_question") {
			sawIndependent = true
		}
		if strings.Contains(fmt.Sprint(r.Messages), "CHECKER: your answer has problems") {
			sawCheck = true
		}
	}
	if !sawCheck || !sawIndependent {
		t.Fatal("the independent checker should send its objection to the coder")
	}
}

func TestDropEcho(t *testing.T) {
	ans := "The Verify function in internal/update/update.go verifies the signature of a release using VerifySignature."
	if dropEcho("The Verify function verifies the signature of a release.", ans) != "" {
		t.Error("an echo of the answer should be dropped")
	}
	if dropEcho("None", ans) != "" {
		t.Error("none should be dropped")
	}
	if dropEcho("I could not check how install.ps1 verifies on Windows.", ans) == "" {
		t.Error("a real caveat should be kept")
	}
}

func TestShortenThought(t *testing.T) {
	long := strings.Repeat("The Verify function checks the signature. ", 4)
	raw := `{"thought":"` + long + `","tool":"read_file","path":"a.go"}`
	got := shortenThought(raw)
	var act Action
	if err := json.Unmarshal([]byte(got), &act); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, got)
	}
	if len(act.Thought) > 60 || act.Tool != "read_file" || act.Path != "a.go" {
		t.Fatalf("got %+v", act)
	}
	if short := `{"thought":"read it","tool":"finish"}`; shortenThought(short) != short {
		t.Fatal("short thoughts should be kept")
	}
}

func TestWriterFormatsAnswer(t *testing.T) {
	formatted := "Totals are computed in `Total`.\n\n## Where\n\n- `internal/cart/cart.go:4` defines `Total`\n- it returns `1`\n\nWant me to add a test?"
	a, _ := newAgent(t, []string{
		`{"thought":"r","tool":"read_file","path":"internal/cart/cart.go"}`,
		"{\"thought\":\"d\",\"tool\":\"finish\",\"message\":\"Total is in `internal/cart/cart.go:4` and returns 1.\"}",
	}, config.Default(), "WRITER:```markdown\n"+formatted+"\n```")
	bigProject(a)
	evs := drain(a, "where is the cart total computed?", Allow)
	d := evs[len(evs)-1].(EvDone)
	if d.Err != nil || d.Summary != formatted {
		t.Fatalf("answer should be the formatted rewrite: %+v", d)
	}
	if wellFormatted("one plain sentence") || !wellFormatted(formatted+"\n- x") {
		t.Fatal("wellFormatted")
	}
}

func TestReviewCommandTaskIsReadOnlyQuestion(t *testing.T) {
	a, _ := newAgent(t, nil, config.Default())
	bigProject(a)
	task := ReviewCommandTask("go test ./...", 1)
	if m := a.classify(task); m != modeQuestion || !readOnlyTask(task) {
		t.Fatalf("mode %v, read-only %v", m, readOnlyTask(task))
	}
}

func TestJSONObjectFromWrappedReply(t *testing.T) {
	for in, want := range map[string]string{
		"```json\n{\"tool\":\"finish\",\"message\":\"a {b}\"}\n```": `{"tool":"finish","message":"a {b}"}`,
		"Here you go: {\"tool\":\"list_dir\"} done":                 `{"tool":"list_dir"}`,
		"no json here": "",
	} {
		if got := jsonObject(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}
