package workspace

import (
	"bufio"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Directories never worth showing to the model.
var skipDirs = map[string]bool{
	".git": true, ".coder": true, "node_modules": true, "vendor": true,
	"dist": true, "build": true, "target": true, "__pycache__": true,
	".venv": true, "venv": true, ".next": true, ".idea": true, ".vscode": true,
	".cache": true, "coverage": true, ".gradle": true, "Pods": true,
}

// ignorer applies a simplified .gitignore (globs, dir/ suffix, no negation).
type ignorer struct{ patterns []string }

func loadIgnore(root string) *ignorer {
	ig := &ignorer{}
	f, err := os.Open(filepath.Join(root, ".gitignore"))
	if err != nil {
		return ig
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "!") {
			continue
		}
		ig.patterns = append(ig.patterns, strings.TrimPrefix(strings.TrimSuffix(l, "/"), "/"))
	}
	return ig
}

func (ig *ignorer) match(rel string, isDir bool) bool {
	base := path.Base(rel)
	if isDir && skipDirs[base] {
		return true
	}
	for _, p := range ig.patterns {
		if ok, _ := path.Match(p, base); ok {
			return true
		}
		if ok, _ := path.Match(p, rel); ok {
			return true
		}
	}
	return false
}

// walk visits non-ignored entries under dir (relative to root).
func (w *Workspace) walk(dir string, fn func(rel string, d fs.DirEntry) error) error {
	start, _, err := w.Resolve(dir)
	if err != nil {
		return err
	}
	return filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		rel, _ := filepath.Rel(w.Root, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if w.ignore.match(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		return fn(rel, d)
	})
}

// Tree renders an indented listing, capped at limit entries so large repos
// do not blow the context window.
func (w *Workspace) Tree(dir string, limit int) (string, error) {
	var sb strings.Builder
	n, truncated := 0, false
	err := w.walk(dir, func(rel string, d fs.DirEntry) error {
		if n >= limit {
			truncated = true
			return fs.SkipAll
		}
		depth := strings.Count(rel, "/")
		sb.WriteString(strings.Repeat("  ", depth))
		sb.WriteString(path.Base(rel))
		if d.IsDir() {
			sb.WriteByte('/')
		}
		sb.WriteByte('\n')
		n++
		return nil
	})
	if truncated {
		fmt.Fprintf(&sb, "… (truncated at %d entries; list a subdirectory for more)\n", limit)
	}
	if n == 0 {
		sb.WriteString("(empty)\n")
	}
	return sb.String(), err
}

// Files returns all non-ignored file paths, sorted.
func (w *Workspace) Files(limit int) []string {
	var out []string
	w.walk(".", func(rel string, d fs.DirEntry) error {
		if len(out) >= limit {
			return fs.SkipAll
		}
		if !d.IsDir() {
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// Search finds lines matching pattern (regexp, or literal if it does not
// compile) across text files.
func (w *Workspace) Search(pattern string, limit int) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		re = regexp.MustCompile(regexp.QuoteMeta(pattern))
	}
	var sb strings.Builder
	hits := 0
	err = w.walk(".", func(rel string, d fs.DirEntry) error {
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > MaxFileSize {
			return nil
		}
		b, err := os.ReadFile(filepath.Join(w.Root, filepath.FromSlash(rel)))
		if err != nil || isBinary(b) {
			return nil
		}
		for i, line := range strings.Split(string(b), "\n") {
			if re.MatchString(line) {
				if len(line) > 200 {
					line = line[:200] + "…"
				}
				fmt.Fprintf(&sb, "%s:%d: %s\n", rel, i+1, strings.TrimSpace(line))
				hits++
				if hits >= limit {
					fmt.Fprintf(&sb, "… (stopped at %d matches)\n", limit)
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if hits == 0 {
		return "no matches", err
	}
	return sb.String(), err
}
