package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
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

// runHeadless runs one task without the interface, for scripts and CI.
// Progress goes to stderr and the final summary to stdout. Anything that
// would need a person (deletes, non-allow-listed commands) is denied
// unless yes is set; questions are left to the agent's judgement.
func runHeadless(task string, ws *workspace.Workspace, router *providers.Router, cfg config.Config, models []ollama.Model, yes bool) error {
	if !config.IsTrusted(ws.Root) && !yes {
		return errors.New("coder has not been given access to this folder yet: run it interactively once, or pass -yes")
	}
	if cfg.Model == "" {
		return errors.New("no model chosen for this project: pass -model NAME (see coder -models)")
	}
	var size uint64
	for _, m := range models {
		if m.Name == cfg.Model {
			size = m.Size
		}
	}
	if yes {
		cfg.Approve = config.Approvals{Edits: true, Deletes: true, Commands: true}
	}
	mem, _ := sysinfo.ReadMemory()
	budget := sysinfo.Plan(mem, size, sysinfo.CPUs(), false)
	if router.IsRemote(cfg.Model) {
		budget = sysinfo.Budget{NumCtx: providers.RemoteNumCtx, NumThread: sysinfo.CPUs()}
	}
	if cfg.NumCtx > 0 {
		budget.NumCtx = cfg.NumCtx
	}

	sess, err := journal.Create(ws.Root)
	if err != nil {
		return err
	}
	defer sess.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ag := &agent.Agent{Client: router, Alternatives: alternatives(router, models, cfg), ChooseSpecialist: specialistChooser(router, models), WS: ws, Journal: sess, Config: cfg, Model: cfg.Model,
		NumCtx: budget.NumCtx, Threads: budget.NumThread}
	events := make(chan agent.Event, 64)
	start := time.Now()
	go ag.Run(ctx, task, nil, events)

	log := os.Stderr
	changes := 0
	for ev := range events {
		switch e := ev.(type) {
		case agent.EvStatus:
			if strings.HasPrefix(e.Text, "checker verifying the answer with ") || strings.HasPrefix(e.Text, "reviewer checking with ") {
				fmt.Fprintln(log, e.Text)
			}
		case agent.EvStep:
			if e.Summary != "" && e.Action.Tool != agent.ToolFinish || e.Role == "tester" || e.Role == "reviewer" {
				fmt.Fprintf(log, "%-8s %s\n", e.Role, e.Summary)
			}
		case agent.EvToolResult:
			if e.Err != nil {
				fmt.Fprintf(log, "%-8s   error: %s\n", "", firstLine(e.Err.Error()))
			}
		case agent.EvChange:
			changes++
			fmt.Fprintf(log, "%-8s   %s %s +%d -%d\n", "", e.Change.Op, e.Change.Path, e.Change.Added, e.Change.Removed)
		case agent.EvApproval:
			fmt.Fprintf(log, "%-8s   denied: %s (pass -yes to allow)\n", "", firstLine(e.Detail))
			e.Reply <- agent.Deny
		case agent.EvSuggest:
			fmt.Fprintf(log, "%-8s   suggested you run: %s (%s)\n", "", e.Command, firstLine(e.Why))
			e.Reply <- agent.SuggestResult{}
		case agent.EvModelChanged:
			fmt.Fprintf(log, "%-8s   switched to %s\n", "", e.Model)
		case agent.EvQuestion:
			// Accept automatic provider recovery. Decisions about the task need user input.
			ans := ""
			for _, o := range e.Options {
				if e.Automatic && o.Recommended {
					ans = "I choose: " + o.Label
				}
			}
			if ans == "" {
				fmt.Fprintf(log, "%-8s   question skipped: %s\n", "", firstLine(e.Text))
			} else {
				fmt.Fprintf(log, "%-8s   question: %s -> %s (recommended)\n", "", firstLine(e.Text), ans)
			}
			e.Reply <- ans
		case agent.EvDone:
			fmt.Fprintf(log, "%s, %d %s\n", time.Since(start).Round(time.Second), changes, pluralS(changes, "change"))
			if e.Err != nil {
				return e.Err
			}
			_, err := io.WriteString(os.Stdout, strings.TrimSpace(e.Summary)+"\n")
			return err
		}
	}
	return nil
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if len(l) > 160 {
		l = l[:159] + "…"
	}
	return l
}

func pluralS(n int, w string) string {
	if n == 1 {
		return w
	}
	return w + "s"
}
