package main

import (
	"testing"

	"github.com/RobertOdhiz/coder/internal/ollama"
	"github.com/RobertOdhiz/coder/internal/providers"
	"github.com/RobertOdhiz/coder/internal/sysinfo"
)

func TestPickSpecialist(t *testing.T) {
	router, errs := providers.NewRouter(&ollama.Client{Base: "http://127.0.0.1:11434"}, []providers.Provider{
		{Name: "groq", Kind: providers.KindOpenAI, BaseURL: "https://example.invalid"},
		{Name: "openai", Kind: providers.KindOpenAI, BaseURL: "https://example.invalid"},
	})
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	const gib = 1 << 30
	models := []ollama.Model{
		{Name: "groq/openai/gpt-oss-120b"},
		{Name: "groq/llama-3.3-70b-versatile"},
		{Name: "openai/gpt-5"},
		{Name: "qwen2.5-coder:7b", Size: 4 * gib},
		{Name: "gemma4:12b", Size: 8 * gib},
		{Name: "tiny-embed", Size: gib},
		{Name: "other:cloud", Size: gib},
	}
	if got := smallerSibling("groq/openai/gpt-oss-120b", []ollama.Model{
		{Name: "groq/openai/gpt-oss-120b"}, {Name: "other/openai/gpt-oss-10b"}, {Name: "groq/openai/gpt-oss-20b"},
	}); got != "groq/openai/gpt-oss-20b" {
		t.Fatalf("smallerSibling returned %q", got)
	}
	mem := sysinfo.Memory{Total: 32 * gib, Available: 16 * gib}
	for _, tc := range []struct {
		main string
		free uint64
		want string
	}{
		{"groq/openai/gpt-oss-120b", 16 * gib, "qwen2.5-coder:7b"},
		{"groq/openai/gpt-oss-120b", gib, "groq/llama-3.3-70b-versatile"},
		{"groq/llama-3.3-70b-versatile", gib, ""},
		{"qwen2.5-coder:7b", 20 * gib, "gemma4:12b"},
		{"qwen2.5-coder:7b", 12 * gib, ""},
	} {
		mem.Available = tc.free
		if got := pickSpecialist(router, models, tc.main, mem); got.Model != tc.want {
			t.Errorf("pickSpecialist(%q, %d GiB) = %q, want %q", tc.main, tc.free/gib, got.Model, tc.want)
		}
	}
}
