// Command coder-eval runs the agent headless against a fixed set of small
// coding tasks and scores each with a hidden check, to measure accuracy
// across prompt and model changes.
//
//	go run ./cmd/coder-eval -model qwen2.5-coder:7b
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/RobertOdhiz/coder/internal/agent"
	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/providers"
	"github.com/RobertOdhiz/coder/internal/sysinfo"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

type result struct {
	task    string
	pass    bool
	steps   int
	tokens  int
	elapsed time.Duration
	note    string
}

func main() {
	model := flag.String("model", "qwen2.5-coder:7b", "Ollama model")
	numCtx := flag.Int("ctx", 8192, "context size (fixed so runs are comparable)")
	only := flag.String("run", "", "only run tasks matching this regexp")
	reps := flag.Int("n", 1, "repetitions per task")
	timeout := flag.Duration("timeout", 8*time.Minute, "per-task time limit")
	keep := flag.Bool("keep", false, "keep task folders for inspection")
	verbose := flag.Bool("v", false, "print every step")
	flag.Parse()

	re, err := regexp.Compile(*only)
	if err != nil {
		fail(err)
	}
	// Hosted models ("groq/…", "anthropic/…") work too, once added with "coder add".
	ps, _ := providers.Load()
	client, errs := providers.NewRouter(ollama.New(), ps)
	for _, e := range errs {
		fmt.Fprintln(os.Stderr, "warning:", e)
	}
	threads := max(1, sysinfo.CPUs()-2)
	base, err := os.MkdirTemp("", "coder-eval-")
	if err != nil {
		fail(err)
	}
	if !*keep {
		defer os.RemoveAll(base)
	}

	var results []result
	for _, t := range tasks {
		if !re.MatchString(t.name) {
			continue
		}
		for i := 0; i < *reps; i++ {
			dir := filepath.Join(base, fmt.Sprintf("%s-%d", t.name, i))
			r := runOne(client, t, dir, *model, *numCtx, threads, *timeout, *verbose)
			results = append(results, r)
			mark := "FAIL"
			if r.pass {
				mark = "pass"
			}
			fmt.Printf("%-4s %-18s %3d steps %6d tok %6s  %s\n", mark, r.task, r.steps, r.tokens,
				r.elapsed.Round(time.Second), r.note)
		}
	}
	passed := 0
	var total time.Duration
	for _, r := range results {
		if r.pass {
			passed++
		}
		total += r.elapsed
	}
	fmt.Printf("\n%d/%d passed  (%s total, model %s, ctx %d)\n", passed, len(results), total.Round(time.Second), *model, *numCtx)
	if *keep {
		fmt.Println("task folders:", base)
	}
}

func runOne(client ollama.Chatter, t task, dir, model string, numCtx, threads int, timeout time.Duration, verbose bool) result {
	r := result{task: t.name}
	for name, body := range t.files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			fail(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			fail(err)
		}
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		fail(err)
	}
	sess, err := journal.Create(dir)
	if err != nil {
		fail(err)
	}
	defer sess.Close()

	cfg := config.Default()
	cfg.Model = model
	cfg.Approve = config.Approvals{Edits: true, Deletes: true, Commands: true}
	ag := &agent.Agent{Client: client, WS: ws, Journal: sess, Config: cfg, Model: model, NumCtx: numCtx, Threads: threads}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	events := make(chan agent.Event, 64)
	start := time.Now()
	go ag.Run(ctx, t.prompt, nil, events)
	for ev := range events {
		switch e := ev.(type) {
		case agent.EvStep:
			if e.Role == "coder" {
				r.steps++
			}
			if verbose {
				fmt.Printf("     %-8s %s\n", e.Role, e.Summary)
			}
		case agent.EvToolResult:
			if verbose && e.Err != nil {
				fmt.Printf("     %-8s error: %s\n", e.Role, oneLine(e.Err.Error()))
			}
		case agent.EvUsage:
			r.tokens = e.TotalPrompt + e.TotalResponse
		case agent.EvSuggest:
			e.Reply <- agent.SuggestResult{} // nobody to run it
		case agent.EvQuestion:
			ans := "" // nobody to ask: the recommendation, or let the agent decide
			for _, o := range e.Options {
				if o.Recommended {
					ans = "I choose: " + o.Label
				}
			}
			e.Reply <- ans
		case agent.EvApproval:
			e.Reply <- agent.Allow
		case agent.EvDone:
			if e.Err != nil {
				r.note = "agent: " + oneLine(e.Err.Error())
			}
			goto checked
		}
	}
checked:
	r.elapsed = time.Since(start)
	cmd := exec.Command("sh", "-c", t.check)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	r.pass = err == nil
	if !r.pass && r.note == "" {
		r.note = "check: " + oneLine(lastLines(string(out), 2))
	}
	return r
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 110 {
		s = s[:109] + "…"
	}
	return s
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "coder-eval:", err)
	os.Exit(1)
}
