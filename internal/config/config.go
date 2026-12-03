// Package config manages the per-project .coder directory and the global
// list of folders the user has granted access to.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Dir is the per-project state directory name.
const Dir = ".coder"

// Config is stored in <project>/.coder/config.toml.
type Config struct {
	Model         string `toml:"model"`
	ExplorerModel string `toml:"explorer_model"` // optional read-only research model
	ReviewModel   string `toml:"review_model"`   // optional answer checker and diff reviewer model
	KeepAlive     string `toml:"keep_alive"`     // how long Ollama keeps the model loaded when idle
	MaxSteps      int    `toml:"max_steps"`      // tool steps per task before stopping
	// NumCtx overrides the automatically planned context size (0 = auto).
	NumCtx int `toml:"num_ctx"`
	// NoReview skips the reviewer agent (faster, less reliable).
	NoReview bool `toml:"no_review"`
	// NoSandbox runs commands without the OS sandbox and source guard.
	NoSandbox bool `toml:"no_sandbox"`
	// SandboxNetwork lets sandboxed commands use the network.
	SandboxNetwork bool `toml:"sandbox_network"`

	Approve Approvals `toml:"approve"`
	// Commands the agent may run without asking (prefix match on the
	// first word), e.g. "go", "npm", "pytest".
	AllowedCommands []string `toml:"allowed_commands"`
}

// Approvals controls which actions run without confirmation.
type Approvals struct {
	Edits    bool `toml:"edits"`    // create/modify files
	Deletes  bool `toml:"deletes"`  // delete files
	Commands bool `toml:"commands"` // run any shell command
}

// Default returns a config with safe defaults.
func Default() Config {
	return Config{
		KeepAlive: "5m",
		MaxSteps:  40,
		Approve:   Approvals{Edits: true},
		AllowedCommands: []string{
			"go", "gofmt", "cargo", "npm", "npx", "node", "pnpm", "yarn",
			"python", "python3", "pytest", "ruff", "tsc", "eslint", "make", "ls", "cat",
		},
	}
}

// Path returns <root>/.coder/config.toml.
func Path(root string) string { return filepath.Join(root, Dir, "config.toml") }

// Load reads the project config. ok is false when none exists yet.
func Load(root string) (cfg Config, ok bool, err error) {
	cfg = Default()
	_, err = toml.DecodeFile(Path(root), &cfg)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), false, nil
	}
	if err != nil {
		return cfg, false, fmt.Errorf("reading %s: %w", Path(root), err)
	}
	return cfg, true, nil
}

// ignored lists what .coder/.gitignore keeps out of version control:
// machine-specific, regenerable or bulky data.
var ignored = []string{"sessions/", "jobs/", "index.json", "*.tmp", "*.db"}

// EnsureGitignore creates .coder/.gitignore or adds entries missing from
// one written by an older version.
func EnsureGitignore(root string) {
	gi := filepath.Join(root, Dir, ".gitignore")
	b, err := os.ReadFile(gi)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	have := map[string]bool{}
	for _, l := range strings.Split(string(b), "\n") {
		have[strings.TrimSpace(l)] = true
	}
	out := string(b)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	added := false
	for _, e := range ignored {
		if !have[e] {
			out += e + "\n"
			added = true
		}
	}
	if added {
		_ = os.WriteFile(gi, []byte(out), 0o644)
	}
}

// Save writes the config atomically and makes sure .coder has a .gitignore
// that keeps bulky session data out of version control.
func Save(root string, cfg Config) error {
	dir := filepath.Join(root, Dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	EnsureGitignore(root)
	f, err := os.CreateTemp(dir, ".config-*.toml")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	f.WriteString("# coder project configuration\n")
	if err := toml.NewEncoder(f).Encode(cfg); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, Path(root))
}

// trustFile lists folders the user has granted access to.
func trustFile() (string, error) {
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "coder", "trusted.json"), nil
}

// IsTrusted reports whether the user previously granted access to root.
func IsTrusted(root string) bool {
	list, _ := readTrusted()
	return slices.Contains(list, root)
}

// Trust records that the user granted access to root.
func Trust(root string) error {
	list, _ := readTrusted()
	if slices.Contains(list, root) {
		return nil
	}
	list = append(list, root)
	p, err := trustFile()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(list, "", "  ")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func readTrusted() ([]string, error) {
	p, err := trustFile()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var list []string
	err = json.Unmarshal(b, &list)
	return list, err
}
