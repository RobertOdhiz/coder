// Command coder is a local, multi-agent coding assistant for the terminal.
//
//	coder [flags] [folder]
//
// With no folder, the current directory is used.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/journal"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/providers"
	"github.com/RobertOdhiz/coder/internal/tui"
	"github.com/RobertOdhiz/coder/internal/update"
	"github.com/RobertOdhiz/coder/internal/workspace"
)

// version is set at build time with -ldflags "-X main.version=…".
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "coder:", err)
		os.Exit(1)
	}
}

func run() error {
	fs := flag.NewFlagSet("coder", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `coder %s — local multi-agent coding assistant

Usage:
  coder [flags] [folder]            open folder (default: current directory)
  coder -p "task" [flags] [folder]  run one task without the interface and exit
  coder add [provider]              connect a hosted model provider (API key)
  coder providers                   list connected providers
  coder remove provider             forget a provider and its key

Flags:
`, version)
		fs.PrintDefaults()
		fmt.Fprint(fs.Output(), `
Environment:
  OLLAMA_HOST   Ollama server address (default http://127.0.0.1:11434)
`)
	}
	if handled, err := providerCommand(os.Args[1:]); handled {
		return err
	}
	showVersion := fs.Bool("version", false, "print version and exit")
	model := fs.String("model", "", "use this model (saved to the project config)")
	yes := fs.Bool("yes", false, "auto-approve all edits, deletes and commands for this run")
	listModels := fs.Bool("models", false, "list installed models and exit")
	prompt := fs.String("p", "", "run this task without the interface, print the result and exit")
	doUpdate := fs.Bool("update", false, "update coder to the latest release (signature-verified)")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Println("coder", version)
		return nil
	}
	if *doUpdate {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return update.Run(ctx, version, func(s string) { fmt.Println(s) })
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return errors.New("expected at most one folder")
	}

	client := ollama.New()
	router, models, err := connectModels(client)
	if err != nil {
		return err
	}
	if *listModels {
		for _, m := range models {
			if router.IsRemote(m.Name) {
				fmt.Printf("%-40s %9s  %s\n", m.Name, "hosted", m.Details.ParameterSize)
			} else {
				fmt.Printf("%-40s %6.1f GB  %s\n", m.Name, float64(m.Size)/1e9, m.Details.ParameterSize)
			}
		}
		return nil
	}
	if len(models) == 0 {
		return errors.New("no models available. Install a local one, for example:\n\n  ollama pull qwen2.5-coder:7b\n\nor connect a hosted provider with: coder add")
	}

	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	if err := ensureDir(dir); err != nil {
		return err
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		return err
	}
	if ws.Root == filepathRoot(ws.Root) || ws.Root == homeDir() {
		return fmt.Errorf("refusing to open %s: choose a project folder, not your home or filesystem root", ws.Root)
	}

	cfg, hasCfg, err := config.Load(ws.Root)
	if err != nil {
		return err
	}
	if *model != "" {
		found := false
		for _, m := range models {
			if m.Name == *model || m.Name == *model+":latest" {
				cfg.Model, found = m.Name, true
			}
		}
		if !found {
			if name, ok := providers.LooksRemote(*model); ok && !router.HasProvider(name) {
				return fmt.Errorf("provider %q is not connected; run: coder add %s", name, name)
			}
			return fmt.Errorf("model %q is not available (see: coder -models)", *model)
		}
		if config.IsTrusted(ws.Root) {
			if err := config.Save(ws.Root, cfg); err != nil {
				return err
			}
		}
	}

	if *prompt != "" {
		return runHeadless(*prompt, ws, router, cfg, models, *yes)
	}

	var resume *journal.State
	if latest := journal.Latest(ws.Root); latest != "" {
		if st, err := journal.Load(latest); err == nil && st.Unfinished && len(st.Messages) > 0 {
			resume = &st
		}
	}

	m := tui.New(tui.Options{
		WS: ws, Client: client, LLM: router, IsRemote: router.IsRemote, Alternatives: alternatives(router, models, cfg), ChooseSpecialist: specialistChooser(router, models), Config: cfg, HasConfig: hasCfg, Models: models,
		Trusted: config.IsTrusted(ws.Root), Version: version, Resume: resume, AutoApprove: *yes,
	})
	// Mouse: click a step to expand it, wheel to scroll. Text can still be
	// selected by holding Option (macOS) or Shift while dragging.
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithMouseCellMotion())
	m.SetProgram(p)
	_, runErr := p.Run()
	m.Shutdown()
	if runErr != nil {
		return runErr
	}
	return nil
}

// ensureDir offers to create a missing project folder.
func ensureDir(dir string) error {
	st, err := os.Stat(dir)
	if err == nil {
		if !st.IsDir() {
			return fmt.Errorf("%s is not a folder", dir)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	abs, _ := filepath.Abs(dir)
	fmt.Printf("%s does not exist. Create it? [y/N] ", abs)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return errors.New("aborted")
	}
	return os.MkdirAll(dir, 0o755)
}

func filepathRoot(p string) string { return filepath.VolumeName(p) + string(filepath.Separator) }

func homeDir() string {
	h, _ := os.UserHomeDir()
	if r, err := filepath.EvalSymlinks(h); err == nil {
		return r
	}
	return h
}
