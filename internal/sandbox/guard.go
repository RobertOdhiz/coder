package sandbox

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Guard limits: projects bigger than this are not snapshotted (the OS
// sandbox still applies).
const (
	maxGuardTotal = 32 << 20
	maxGuardFile  = 1 << 20
)

var sourceExt = map[string]bool{
	".go": true, ".py": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true,
	".rs": true, ".java": true, ".kt": true, ".kts": true, ".cs": true, ".rb": true, ".php": true, ".swift": true,
	".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true, ".scala": true, ".sql": true, ".sh": true,
	".html": true, ".css": true, ".scss": true, ".vue": true, ".svelte": true,
	".toml": true, ".yaml": true, ".yml": true, ".ini": true, ".cfg": true, ".gradle": true,
}

var sourceNames = map[string]bool{
	"go.mod": true, "go.sum": true, "package.json": true, "package-lock.json": true, "yarn.lock": true,
	"pnpm-lock.yaml": true, "requirements.txt": true, "Pipfile": true, "Pipfile.lock": true, "poetry.lock": true,
	"Cargo.lock": true, "Makefile": true, "Dockerfile": true, "Gemfile": true, "Gemfile.lock": true,
}

// Protected reports whether a project file is source or configuration
// that commands must not change.
func Protected(rel string) bool {
	base := filepath.Base(rel)
	if sourceNames[base] || strings.HasPrefix(base, ".env") {
		return true
	}
	return sourceExt[strings.ToLower(filepath.Ext(base))]
}

// Snapshot holds the content of every protected file before a command.
type Snapshot struct {
	root  string
	files map[string][]byte
	ok    bool // false if the project was too big to snapshot
}

// skipDirs are never source (dependencies, build output, VCS, coder).
var skipDirs = map[string]bool{".git": true, ".coder": true, "node_modules": true, "vendor": true, "target": true,
	"dist": true, "build": true, "__pycache__": true, ".venv": true, "venv": true, ".next": true, ".cache": true}

// Take snapshots the protected files under root.
func Take(root string) *Snapshot {
	s := &Snapshot{root: root, files: map[string][]byte{}, ok: true}
	total := 0
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		if !d.Type().IsRegular() || !Protected(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxGuardFile {
			return nil
		}
		if total += int(info.Size()); total > maxGuardTotal {
			s.ok = false
			return fs.SkipAll
		}
		if b, err := os.ReadFile(p); err == nil {
			s.files[filepath.ToSlash(rel)] = b
		}
		return nil
	})
	if !s.ok {
		s.files = nil
	}
	return s
}

// Restore undoes any change a command made to protected files: modified
// or deleted files get their content back, new ones are removed. It
// returns what it restored, as "path (changed|deleted|created)".
func (s *Snapshot) Restore() []string { return s.RestoreExcept(nil) }

// RestoreExcept is Restore, leaving alone paths for which skip is true
// (files the agent itself changed while a background job ran).
func (s *Snapshot) RestoreExcept(skip func(rel string) bool) []string {
	if s == nil || !s.ok {
		return nil
	}
	if skip == nil {
		skip = func(string) bool { return false }
	}
	var out []string
	for rel, before := range s.files {
		if skip(rel) {
			continue
		}
		p := filepath.Join(s.root, filepath.FromSlash(rel))
		now, err := os.ReadFile(p)
		switch {
		case err != nil:
			os.MkdirAll(filepath.Dir(p), 0o755)
			if os.WriteFile(p, before, 0o644) == nil {
				out = append(out, rel+" (deleted)")
			}
		case !bytes.Equal(now, before):
			if os.WriteFile(p, before, 0o644) == nil {
				out = append(out, rel+" (changed)")
			}
		}
	}
	after := Take(s.root)
	for rel := range after.files {
		if _, had := s.files[rel]; !had && !skip(rel) {
			if os.Remove(filepath.Join(s.root, filepath.FromSlash(rel))) == nil {
				out = append(out, rel+" (created)")
			}
		}
	}
	sort.Strings(out)
	return out
}
