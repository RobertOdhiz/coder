package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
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
	fmt.Print("Checking the connection… ")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ids, err := c.Models(ctx)
	if err != nil {
		fmt.Println("failed")
		return fmt.Errorf("could not list the provider’s models; nothing was saved: %w", err)
	}
	if len(ids) == 0 {
		fmt.Println("no usable models")
		return errors.New("the provider returned no usable models; nothing was saved")
	}
	example := pre.Example
	if !slices.Contains(ids, example) {
		example = ids[0]
	}
	if pre.Name == "ollama-cloud" {
		// The cloud catalog is public, so listing models cannot validate the key.
		_, err := c.Chat(ctx, ollama.ChatRequest{
			Model:    example,
			Messages: []ollama.Message{{Role: "user", Content: "Reply with OK."}},
		}, nil)
		if err != nil {
			fmt.Println("failed")
			return fmt.Errorf("the Ollama Cloud connection could not be verified; nothing was saved: %w", err)
		}
	}
	fmt.Printf("ok, %d models\n", len(ids))
	if err := providers.Save(p); err != nil {
		return err
	}
	file, _ := providers.File()
	if key != "" {
		fmt.Printf("Saved to %s (readable only by you).\n", file)
	} else if envHint == "" {
		fmt.Printf("Saved to %s; coder will use Anthropic SDK credentials.\n", file)
	} else {
		fmt.Printf("Saved to %s; the key is read from your environment each time.\n", file)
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	type localResult struct {
		models []ollama.Model
		err    error
	}
	localDone := make(chan localResult, 1)
	go func() {
		models, err := client.Models(ctx)
		localDone <- localResult{models, err}
	}()
	remote, rerrs := router.RemoteModels(ctx)
	local := <-localDone
	sort.Slice(local.models, func(i, j int) bool { return local.models[i].Name < local.models[j].Name })
	errs = append(errs, rerrs...)
	if local.err != nil && len(remote) == 0 {
		return nil, nil, errors.Join(append(errs, local.err)...)
	}
	for _, e := range errs {
		fmt.Fprintln(os.Stderr, "coder: warning:", e)
	}
	return router, append(local.models, remote...), nil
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

// specialistChooser recomputes the memory budget at the start of each
// task and uses the current catalog without making more provider calls.
func specialistChooser(router *providers.Router, models []ollama.Model) func(string) agent.Specialist {
	return func(main string) agent.Specialist {
		mem, _ := sysinfo.ReadMemory()
		return pickSpecialist(router, models, main, mem)
	}
}

func pickSpecialist(router *providers.Router, models []ollama.Model, main string, mem sysinfo.Memory) agent.Specialist {
	if mem.Total > 0 && router.Ollama.IsLoopback() {
		if !router.IsRemote(main) {
			// Leave room for the main model even when Ollama has not loaded it yet.
			for _, m := range models {
				if m.Name == main {
					mem.Available -= min(mem.Available, m.Size)
					break
				}
			}
		}

		var pick agent.Specialist
		var pickSize uint64
		var pickCoder bool
		for _, m := range models {
			if m.Name == main || router.IsRemote(m.Name) || !m.IsLocalChat() {
				continue
			}
			budget := sysinfo.Plan(mem, m.Size, sysinfo.CPUs(), false)
			if budget.Warning != "" || budget.NumCtx < 8192 {
				continue
			}
			coder := strings.Contains(strings.ToLower(m.Name), "coder")
			if pick.Model == "" || coder && !pickCoder || coder == pickCoder && m.Size < pickSize {
				pick = agent.Specialist{Model: m.Name, NumCtx: budget.NumCtx, Threads: budget.NumThread}
				pickSize, pickCoder = m.Size, coder
			}
		}
		if pick.Model != "" {
			return pick
		}
	}

	// A hosted main model may use another listed chat model from the same
	// provider. Never introduce a second hosted provider automatically.
	if router.IsRemote(main) {
		if sibling := smallerSibling(main, models); sibling != "" {
			return agent.Specialist{Model: sibling, NumCtx: providers.RemoteNumCtx}
		}
		provider, _, _ := strings.Cut(main, "/")
		if preset, ok := providers.FindPreset(provider); ok && preset.Example != "" {
			for _, m := range models {
				if m.Name != main && m.Name == provider+"/"+preset.Example {
					return agent.Specialist{Model: m.Name, NumCtx: providers.RemoteNumCtx}
				}
			}
		}
	}
	return agent.Specialist{}
}

var parameterSuffix = regexp.MustCompile(`(?i)[-:]([0-9]+)b$`)

// smallerSibling uses parameter counts only to find a cheaper-to-run
// variant in the same named family, never to compare unrelated models.
func smallerSibling(main string, models []ollama.Model) string {
	match := parameterSuffix.FindStringSubmatchIndex(main)
	if match == nil {
		return ""
	}
	family := main[:match[2]]
	smallest, _ := strconv.Atoi(main[match[2]:match[3]])
	pick := ""
	for _, m := range models {
		if !strings.HasPrefix(m.Name, family) {
			continue
		}
		size, ok := strings.CutSuffix(m.Name[len(family):], "b")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(size)
		if err == nil && n > 0 && n < smallest {
			pick, smallest = m.Name, n
		}
	}
	return pick
}
