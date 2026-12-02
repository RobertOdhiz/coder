package providers

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/RobertOdhiz/coder/internal/ollama"
)

// Remote is a hosted model API.
type Remote interface {
	ollama.Chatter
	Models(ctx context.Context) ([]string, error)
}

// Connect returns the client for a configured provider.
func Connect(p Provider) (Remote, error) {
	key, _ := p.Key()
	switch p.Kind {
	case KindAnthropic:
		return NewAnthropic(key), nil
	case KindGemini:
		if key == "" {
			return nil, fmt.Errorf("%s: no API key (run: coder add %s)", p.Name, p.Name)
		}
		return NewGemini(p.BaseURL, key), nil
	case KindOpenAI:
		if p.BaseURL == "" {
			return nil, fmt.Errorf("%s: no base URL", p.Name)
		}
		return NewOpenAI(p.Name, p.BaseURL, key), nil
	}
	return nil, fmt.Errorf("%s: unknown kind %q", p.Name, p.Kind)
}

// Router sends "<provider>/<model>" to that provider and every other model
// to the local Ollama server.
type Router struct {
	Ollama  *ollama.Client
	remotes map[string]Remote
	order   []string
}

// NewRouter connects the given providers. Providers that cannot be used
// are reported and left out.
func NewRouter(ol *ollama.Client, ps []Provider) (*Router, []error) {
	r := &Router{Ollama: ol, remotes: map[string]Remote{}}
	var errs []error
	for _, p := range ps {
		c, err := Connect(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		r.Add(p.Name, c)
	}
	return r, errs
}

// Add registers a remote client under name.
func (r *Router) Add(name string, c Remote) {
	if _, ok := r.remotes[name]; !ok {
		r.order = append(r.order, name)
	}
	r.remotes[name] = c
}

// split returns the provider and model of a hosted model name.
func (r *Router) split(model string) (string, string, bool) {
	name, rest, ok := strings.Cut(model, "/")
	if !ok || rest == "" {
		return "", "", false
	}
	if _, known := r.remotes[name]; !known {
		return "", "", false // e.g. an Ollama model such as "ibm/granite3.3:8b"
	}
	return name, rest, true
}

// HasProvider reports whether a provider is connected.
func (r *Router) HasProvider(name string) bool { _, ok := r.remotes[name]; return ok }

// RemoteNumCtx is the context window coder plans for hosted models (they
// all offer at least this much); num_ctx in the config overrides it.
const RemoteNumCtx = 32768

// IsRemote reports whether model is served by a hosted provider.
func (r *Router) IsRemote(model string) bool {
	_, _, ok := r.split(model)
	return ok
}

// LooksRemote reports whether model names a provider coder knows, even if
// that provider is not set up (to give a helpful error).
func LooksRemote(model string) (string, bool) {
	name, _, ok := strings.Cut(model, "/")
	if !ok {
		return "", false
	}
	_, known := FindPreset(name)
	return name, known
}

func (r *Router) Chat(ctx context.Context, req ollama.ChatRequest, onToken func(string)) (ollama.ChatResult, error) {
	if name, model, ok := r.split(req.Model); ok {
		req.Model = model
		return r.remotes[name].Chat(ctx, req, onToken)
	}
	return r.Ollama.Chat(ctx, req, onToken)
}

// RemoteModels lists every hosted model as "<provider>/<model>", asking
// the providers in parallel. A provider that fails is reported, not fatal.
func (r *Router) RemoteModels(ctx context.Context) ([]ollama.Model, []error) {
	type result struct {
		name string
		ids  []string
		err  error
	}
	ch := make(chan result, len(r.order))
	var wg sync.WaitGroup
	for _, name := range r.order {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			ids, err := r.remotes[name].Models(ctx)
			ch <- result{name, ids, err}
		}(name)
	}
	wg.Wait()
	close(ch)
	var out []ollama.Model
	var errs []error
	for res := range ch {
		if res.err != nil {
			errs = append(errs, res.err)
			continue
		}
		for _, id := range res.ids {
			m := ollama.Model{Name: res.name + "/" + id}
			m.Details.Family = "remote"
			m.Details.ParameterSize = res.name
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, errs
}

// Choice is a model to offer when the current one cannot be used.
type Choice struct {
	Model    string
	Provider string // "ollama" for local models
	Local    bool
}

// Alternatives lists one model from each other connected provider, then a
// local Ollama model if any is installed, for when current is unavailable.
func (r *Router) Alternatives(current string, models []ollama.Model) []Choice {
	cur := "ollama"
	if name, _, ok := r.split(current); ok {
		cur = name
	}
	var out []Choice
	for _, name := range r.order {
		if name == cur {
			continue
		}
		pick := ""
		if pre, ok := FindPreset(name); ok && pre.Example != "" {
			for _, m := range models {
				if m.Name == name+"/"+pre.Example {
					pick = m.Name
				}
			}
		}
		for _, m := range models {
			if pick == "" && strings.HasPrefix(m.Name, name+"/") {
				pick = m.Name
			}
		}
		if pick != "" {
			out = append(out, Choice{Model: pick, Provider: name})
		}
	}
	if cur != "ollama" {
		local := ""
		for _, m := range models {
			if r.IsRemote(m.Name) {
				continue
			}
			if local == "" || (strings.Contains(m.Name, "coder") && !strings.Contains(local, "coder")) {
				local = m.Name
			}
		}
		if local != "" {
			out = append(out, Choice{Model: local, Provider: "ollama", Local: true})
		}
	}
	return out
}
