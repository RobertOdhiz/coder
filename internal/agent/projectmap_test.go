package agent

import (
	"strings"
	"testing"

	"github.com/RobertOdhiz/coder/internal/config"
)

func TestLeadingDoc(t *testing.T) {
	cases := map[string]string{
		"// Package agent runs the loop. More text.\npackage agent":      "Package agent runs the loop.",
		"//go:build !windows\n\n// Command x does y.\npackage main":      "Command x does y.",
		"#!/usr/bin/env python\n\"\"\"Shop cart helpers.\n\nMore.\"\"\"": "Shop cart helpers.",
		"package main\n// late comment":                                  "",
	}
	for src, want := range cases {
		if got := leadingDoc(src); got != want {
			t.Errorf("leadingDoc(%q) = %q, want %q", src, got, want)
		}
	}
}

func TestProjectMap(t *testing.T) {
	a, _ := newAgent(t, nil, config.Default())
	a.WS.WriteFile("cmd/app/main.go", []byte("// Command app serves the shop.\npackage main\n"))
	a.WS.WriteFile("internal/cart/cart.go", []byte("// Package cart holds the basket.\npackage cart\n"))
	a.WS.WriteFile("internal/cart/cart_test.go", []byte("package cart\n"))
	a.WS.WriteFile("README.md", []byte("# app\n"))
	m := a.projectMap()
	for _, want := range []string{"cmd/app/ — Command app serves the shop.", "internal/cart/ — Package cart holds the basket.", "cart.go, cart_test.go", "(root)", "README.md"} {
		if !strings.Contains(m, want) {
			t.Errorf("map lacks %q:\n%s", want, m)
		}
	}
	if !reIntentOnly.MatchString("I'll read the main.go file again") || reIntentOnly.MatchString("The project has two commands") {
		t.Error("reIntentOnly")
	}
}
