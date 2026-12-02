package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/RobertOdhiz/coder/internal/agent"
	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/providers"
	"github.com/RobertOdhiz/coder/internal/sysinfo"
)

// providerCommand handles "coder add", "coder remove" and "coder
// providers". handled is false for anything else.
func providerCommand(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "add":
		return true, addProvider(args[1:])
	case "remove", "rm":
		if len(args) != 2 {
			return true, errors.New("usage: coder remove PROVIDER")
		}
		ok, err := providers.Remove(args[1])
		if err != nil {
			return true, err
		}
		if !ok {
			return true, fmt.Errorf("no saved provider named %q (see: coder providers)", args[1])
		}
		fmt.Printf("Removed %s and its saved key.\n", args[1])
		return true, nil
	case "providers":
		return true, listProviders()
	}
	return false, nil
}

func addProvider(args []string) error {
	in := bufio.NewReader(os.Stdin)
	interactive := term.IsTerminal(int(os.Stdin.Fd()))
	avail := providers.AvailablePresets()

	var pre providers.Preset
	if len(args) > 0 {
		p, ok := providers.FindPreset(args[0])
		if !ok || !p.Available() {
			return fmt.Errorf("unknown provider %q. Available: %s", args[0], presetNames(avail))
		}
		pre = p
	} else {
		if !interactive {
			return fmt.Errorf("usage: coder add PROVIDER (one of: %s)", presetNames(avail))
		}
		fmt.Println("Which provider?")
		for i, p := range avail {
			fmt.Printf("  %d. %-12s %s\n", i+1, p.Name, p.Label)
		}
		fmt.Print("Number: ")
		line, _ := in.ReadString('\n')
		n, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || n < 1 || n > len(avail) {
			return errors.New("no provider chosen")
		}
		pre = avail[n-1]
	}

	fmt.Printf("\n%s: your prompts and the project files coder reads are sent to %s to answer them.\n", pre.Label, pre.Label)
	fmt.Printf("Get an API key at: %s\n", pre.KeyHelp)
	envHint := ""
	for _, e := range pre.EnvKeys {
		if os.Getenv(e) != "" {
			envHint = e
			break
		}
	}
	var key string
	switch {
	case interactive:
		prompt := "Paste the API key (input is hidden): "
		if envHint != "" {
			prompt = fmt.Sprintf("Paste the API key, or press enter to use $%s: ", envHint)
		} else if pre.Kind == providers.KindAnthropic {
			prompt = "Paste the API key, or press enter to use your \"ant auth login\" credentials: "
		}
		fmt.Print(prompt)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		key = strings.TrimSpace(string(b))
	default:
		b, _ := io.ReadAll(io.LimitReader(in, 4096)) // e.g. echo "$KEY" | coder add groq
		key = strings.TrimSpace(string(b))
	}
	if key == "" && envHint == "" && pre.Kind != providers.KindAnthropic {
		return errors.New("no API key given")
	}

	p := providers.Provider{Name: pre.Name, Kind: pre.Kind, BaseURL: pre.BaseURL, APIKey: key}
	c, err := providers.Connect(p)
	if err != nil {
		return err
	}
	fmt.Print("Checking the key… ")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ids, err := c.Models(ctx)
	if err != nil {
		fmt.Println("failed")
		return fmt.Errorf("the key did not work, nothing was saved: %w", err)
	}
	fmt.Printf("ok, %d models\n", len(ids))
	if err := providers.Save(p); err != nil {
		return err
	}
	file, _ := providers.File()
	if key != "" {
		fmt.Printf("Saved to %s (readable only by you).\n", file)
	} else {
		fmt.Printf("Saved to %s; the key is read from your environment each time.\n", file)
	}
	example := pre.Example
	if example == "" && len(ids) > 0 {
		example = ids[0]
	}
	fmt.Printf("\nUse it with /model in coder, or: coder -model %s/%s\n", pre.Name, example)
	return nil
}

func listProviders() error {
	ps, err := providers.Load()
	if err != nil {
		return err
	}
	if len(ps) == 0 {
		fmt.Printf("No hosted providers set up. Add one with: coder add (%s)\n", presetNames(providers.AvailablePresets()))
		return nil
	}
	for _, p := range ps {
		key, src := p.Key()
		shown := "no key"
		if key != "" {
			shown = providers.Mask(key) + " (" + src + ")"
		} else if p.Kind == providers.KindAnthropic {
			shown = "SDK credentials (ant auth login)"
		}
		fmt.Printf("%-12s %s\n", p.Name, shown)
	}
	return nil
}

func presetNames(ps []providers.Preset) string {
	var names []string
	for _, p := range ps {
		names = append(names, p.Name)
	}
	return strings.Join(names, ", ")
}

// connectModels builds the model router and lists every usable model:
// local Ollama models first, then hosted ones. Ollama being off is fine
// when a hosted provider is set up.
func connectModels(client *ollama.Client) (*providers.Router, []ollama.Model, error) {
	ps, perr := providers.Load()
	router, errs := providers.NewRouter(client, ps)
	if perr != nil {
		errs = append(errs, perr)
	}
	local, lerr := client.Models(context.Background())
	sort.Slice(local, func(i, j int) bool { return local[i].Name < local[j].Name })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	remote, rerrs := router.RemoteModels(ctx)
	errs = append(errs, rerrs...)
	for _, e := range errs {
		fmt.Fprintln(os.Stderr, "coder: warning:", e)
	}
	if lerr != nil && len(remote) == 0 {
		return nil, nil, lerr
	}
	return router, append(local, remote...), nil
}

// alternatives returns what to offer when a model is unavailable: one
// model per other connected provider, then a local model, each with the
// context size it would get.
func alternatives(router *providers.Router, models []ollama.Model, cfg config.Config) func(string) []agent.Alternative {
	return func(current string) []agent.Alternative {
		var out []agent.Alternative
		for _, c := range router.Alternatives(current, models) {
			alt := agent.Alternative{Model: c.Model, Local: c.Local, NumCtx: providers.RemoteNumCtx, Threads: sysinfo.CPUs()}
			if c.Local {
				var size uint64
				for _, m := range models {
					if m.Name == c.Model {
						size = m.Size
					}
				}
				mem, _ := sysinfo.ReadMemory()
				b := sysinfo.Plan(mem, size, sysinfo.CPUs(), false)
				alt.NumCtx, alt.Threads = b.NumCtx, b.NumThread
			}
			if cfg.NumCtx > 0 {
				alt.NumCtx = cfg.NumCtx
			}
			out = append(out, alt)
		}
		return out
	}
}
