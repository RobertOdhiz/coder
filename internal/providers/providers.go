// Package providers connects coder to hosted models (Claude, Gemini,
// OpenAI, Groq and any OpenAI-compatible service) next to local Ollama
// models. A hosted model is named "<provider>/<model>", for example
// "groq/llama-3.3-70b-versatile" or "anthropic/claude-opus-5-5".
package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Kinds of API a provider speaks.
const (
	KindOpenAI    = "openai"    // OpenAI-compatible Chat Completions
	KindAnthropic = "anthropic" // Claude Messages API (official SDK)
	ollamaCloud   = "ollama-cloud"
	KindGemini    = "gemini" // Gemini generateContent API
)

// Preset is a known provider.
type Preset struct {
	Name    string
	Label   string
	Kind    string
	BaseURL string
	EnvKeys []string // environment variables that may hold the key
	KeyHelp string   // where to get a key
	Example string   // a model to suggest
	// Stable providers have been tested end to end and are offered to
	// everyone. The others are rolled out one at a time: they can only be
	// used with CODER_EXPERIMENTAL_PROVIDERS=1 while they are being tested.
	Stable bool
}

// Experimental reports whether untested providers are enabled.
func Experimental() bool { return os.Getenv("CODER_EXPERIMENTAL_PROVIDERS") == "1" }

// Available reports whether a preset may be used now.
func (p Preset) Available() bool { return p.Stable || Experimental() }

// AvailablePresets lists the presets that may be used now.
func AvailablePresets() []Preset {
	var out []Preset
	for _, p := range Presets {
		if p.Available() {
			out = append(out, p)
		}
	}
	return out
}

// Presets are the providers "coder add" knows by name. Anything else that
// speaks the OpenAI API can be added as a custom provider with a URL.
var Presets = []Preset{
	{Name: "anthropic", Label: "Anthropic (Claude)", Kind: KindAnthropic, EnvKeys: []string{"ANTHROPIC_API_KEY"},
		KeyHelp: "Claude Console → Settings → API keys", Example: "claude-opus-5-5", Stable: true},
	{Name: "gemini", Label: "Google Gemini", Kind: KindGemini, BaseURL: "https://generativelanguage.googleapis.com/v1beta",
		EnvKeys: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}, KeyHelp: "https://aistudio.google.com/apikey", Example: "gemini-2.5-pro", Stable: true},
	{Name: "openai", Label: "OpenAI", Kind: KindOpenAI, BaseURL: "https://api.openai.com/v1",
		EnvKeys: []string{"OPENAI_API_KEY"}, KeyHelp: "https://platform.openai.com/api-keys", Example: "gpt-5", Stable: true},
	{Name: "groq", Label: "Groq", Kind: KindOpenAI, BaseURL: "https://api.groq.com/openai/v1",
		EnvKeys: []string{"GROQ_API_KEY"}, KeyHelp: "https://console.groq.com/keys", Example: "llama-3.3-70b-versatile", Stable: true},
	{Name: ollamaCloud, Label: "Ollama Cloud", Kind: KindOpenAI, BaseURL: "https://ollama.com/v1",
		EnvKeys: []string{"OLLAMA_API_KEY"}, KeyHelp: "https://ollama.com/settings/keys", Example: "gemma4:31b", Stable: true},
	{Name: "openrouter", Label: "OpenRouter (many models, one key)", Kind: KindOpenAI, BaseURL: "https://openrouter.ai/api/v1",
		EnvKeys: []string{"OPENROUTER_API_KEY"}, KeyHelp: "https://openrouter.ai/keys"},
	{Name: "deepseek", Label: "DeepSeek", Kind: KindOpenAI, BaseURL: "https://api.deepseek.com/v1",
		EnvKeys: []string{"DEEPSEEK_API_KEY"}, KeyHelp: "https://platform.deepseek.com/api_keys", Example: "deepseek-chat"},
	{Name: "mistral", Label: "Mistral", Kind: KindOpenAI, BaseURL: "https://api.mistral.ai/v1",
		EnvKeys: []string{"MISTRAL_API_KEY"}, KeyHelp: "https://console.mistral.ai/api-keys", Example: "codestral-latest"},
	{Name: "xai", Label: "xAI (Grok)", Kind: KindOpenAI, BaseURL: "https://api.x.ai/v1",
		EnvKeys: []string{"XAI_API_KEY"}, KeyHelp: "https://console.x.ai"},
}

// FindPreset returns the preset with that name.
func FindPreset(name string) (Preset, bool) {
	for _, p := range Presets {
		if p.Name == name {
			return p, true
		}
	}
	return Preset{}, false
}

// Provider is a configured provider, as stored in providers.json.
type Provider struct {
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	BaseURL string `json:"base_url,omitempty"`
	APIKey  string `json:"api_key,omitempty"` // empty: use the environment
}

// Key returns the API key: the stored one, else the first set environment
// variable the preset names, and where it came from.
func (p Provider) Key() (key, source string) {
	if p.APIKey != "" {
		return p.APIKey, "saved"
	}
	if pre, ok := FindPreset(p.Name); ok {
		for _, e := range pre.EnvKeys {
			if v := os.Getenv(e); v != "" {
				return v, "$" + e
			}
		}
	}
	return "", ""
}

// Mask shows a key's last four characters only.
func Mask(key string) string {
	if len(key) <= 8 {
		return strings.Repeat("•", len(key))
	}
	return "••••" + key[len(key)-4:]
}

// File is where providers are stored. It holds API keys, so it is
// readable by the user only.
func File() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "coder", "providers.json"), nil
}

// Load returns the configured providers that are rolled out (see
// Preset.Stable), plus available presets whose key is set in the
// environment (so an exported GROQ_API_KEY works without "coder add").
func Load() ([]Provider, error) {
	saved, err := loadFile()
	var ps []Provider
	have := map[string]bool{}
	for _, p := range saved {
		have[p.Name] = true
		pre, known := FindPreset(p.Name)
		if known && !pre.Available() {
			continue // saved while testing; not rolled out yet
		}
		if !known && !Experimental() {
			continue // custom OpenAI-compatible URLs are not rolled out yet
		}
		ps = append(ps, p)
	}
	for _, pre := range AvailablePresets() {
		if have[pre.Name] {
			continue
		}
		p := Provider{Name: pre.Name, Kind: pre.Kind, BaseURL: pre.BaseURL}
		if k, _ := p.Key(); k != "" {
			ps = append(ps, p)
		}
	}
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	return ps, err
}

func loadFile() ([]Provider, error) {
	p, err := File()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ps []Provider
	if err := json.Unmarshal(b, &ps); err != nil {
		return nil, fmt.Errorf("reading %s: %w", p, err)
	}
	return ps, nil
}

// Save adds or replaces a provider.
func Save(p Provider) error {
	ps, err := loadFile()
	if err != nil {
		return err
	}
	out := ps[:0]
	for _, q := range ps {
		if q.Name != p.Name {
			out = append(out, q)
		}
	}
	return writeFile(append(out, p))
}

// Remove deletes a provider. It reports false if none was saved by that name.
func Remove(name string) (bool, error) {
	ps, err := loadFile()
	if err != nil {
		return false, err
	}
	out := ps[:0]
	found := false
	for _, q := range ps {
		if q.Name == name {
			found = true
			continue
		}
		out = append(out, q)
	}
	if !found {
		return false, nil
	}
	return true, writeFile(out)
}

func writeFile(ps []Provider) error {
	p, err := File()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(ps, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ValidName reports whether name can be used for a custom provider.
func ValidName(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
