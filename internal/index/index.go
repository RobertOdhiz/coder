// Package index keeps a symbol index of the project (functions, types,
// classes, methods) in .coder/index.json, so the agents can jump straight
// to a definition instead of guessing regex searches. It is updated
// incrementally: only files whose size or modification time changed are
// re-parsed.
package index

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// File name inside the .coder directory.
const File = "index.json"

const (
	maxFileSize = 512 * 1024 // larger files are skipped (usually generated)
	maxFiles    = 20000
	version     = 1
)

// Symbol is one definition.
type Symbol struct {
	Name string `json:"n"`
	Kind string `json:"k"` // func, method, type, class, const, var...
	Path string `json:"p"`
	Line int    `json:"l"`
	Sig  string `json:"s,omitempty"` // the definition line, trimmed
}

type fileEntry struct {
	Size    int64    `json:"size"`
	ModTime int64    `json:"mtime"`
	Symbols []Symbol `json:"syms,omitempty"`
}

// Index maps files to their symbols. Safe for concurrent use.
type Index struct {
	root string

	mu      sync.RWMutex
	Version int                   `json:"version"`
	Files   map[string]*fileEntry `json:"files"`
	dirty   bool
}

func path(root string) string { return filepath.Join(root, ".coder", File) }

// Load reads the saved index for root, or returns an empty one.
func Load(root string) *Index {
	ix := &Index{root: root, Version: version, Files: map[string]*fileEntry{}}
	b, err := os.ReadFile(path(root))
	if err != nil {
		return ix
	}
	var saved Index
	if json.Unmarshal(b, &saved) != nil || saved.Version != version || saved.Files == nil {
		return ix // corrupt or old format: rebuild
	}
	ix.Files = saved.Files
	return ix
}

// Update re-parses files (relative, slash-separated paths) that changed
// since the last update and forgets files that no longer exist. It
// returns how many files were parsed.
func (ix *Index) Update(files []string) int {
	if len(files) > maxFiles {
		files = files[:maxFiles]
	}
	present := make(map[string]bool, len(files))
	parsed := 0
	for _, rel := range files {
		present[rel] = true
		if !supported(rel) {
			continue
		}
		st, err := os.Stat(filepath.Join(ix.root, filepath.FromSlash(rel)))
		if err != nil || st.Size() > maxFileSize {
			continue
		}
		ix.mu.RLock()
		e := ix.Files[rel]
		ix.mu.RUnlock()
		if e != nil && e.Size == st.Size() && e.ModTime == st.ModTime().UnixNano() {
			continue
		}
		ix.refresh(rel, st.Size(), st.ModTime())
		parsed++
	}
	ix.mu.Lock()
	for rel := range ix.Files {
		if !present[rel] {
			delete(ix.Files, rel)
			ix.dirty = true
		}
	}
	ix.mu.Unlock()
	return parsed
}

// Touch re-indexes one file after the agent changed or deleted it.
func (ix *Index) Touch(rel string) {
	st, err := os.Stat(filepath.Join(ix.root, filepath.FromSlash(rel)))
	if err != nil {
		ix.mu.Lock()
		if _, ok := ix.Files[rel]; ok {
			delete(ix.Files, rel)
			ix.dirty = true
		}
		ix.mu.Unlock()
		return
	}
	if supported(rel) && st.Size() <= maxFileSize {
		ix.refresh(rel, st.Size(), st.ModTime())
	}
}

func (ix *Index) refresh(rel string, size int64, mod time.Time) {
	src, err := os.ReadFile(filepath.Join(ix.root, filepath.FromSlash(rel)))
	if err != nil {
		return
	}
	syms := extract(rel, src)
	ix.mu.Lock()
	ix.Files[rel] = &fileEntry{Size: size, ModTime: mod.UnixNano(), Symbols: syms}
	ix.dirty = true
	ix.mu.Unlock()
}

// Save writes the index atomically if it changed.
func (ix *Index) Save() error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if !ix.dirty {
		return nil
	}
	b, err := json.Marshal(ix)
	if err != nil {
		return err
	}
	p := path(ix.root)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		os.Remove(tmp)
		return err
	}
	ix.dirty = false
	return nil
}

// Len returns the number of indexed symbols.
func (ix *Index) Len() int {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	n := 0
	for _, e := range ix.Files {
		n += len(e.Symbols)
	}
	return n
}

// All returns every indexed symbol name.
func (ix *Index) All() []string {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	var out []string
	for _, e := range ix.Files {
		for _, s := range e.Symbols {
			out = append(out, s.Name)
		}
	}
	return out
}

// Find returns symbols whose name matches q: exact matches first, then
// case-insensitive, prefix and substring matches. A "Type.Method" query
// also matches methods by their receiver.
func (ix *Index) Find(q string, limit int) []Symbol {
	q = strings.TrimSpace(q)
	if q == "" {
		return nil
	}
	lq := strings.ToLower(q)
	type hit struct {
		s     Symbol
		score int
	}
	var hits []hit
	ix.mu.RLock()
	for _, e := range ix.Files {
		for _, s := range e.Symbols {
			ln := strings.ToLower(s.Name)
			score := 0
			switch {
			case s.Name == q:
				score = 5
			case ln == lq:
				score = 4
			case strings.EqualFold(lastPart(s.Name), q): // "review" finds Agent.review
				score = 3
			case strings.HasPrefix(ln, lq):
				score = 2
			case strings.Contains(ln, lq):
				score = 1
			}
			if score > 0 {
				hits = append(hits, hit{s, score})
			}
		}
	}
	ix.mu.RUnlock()
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if hits[i].s.Path != hits[j].s.Path {
			return hits[i].s.Path < hits[j].s.Path
		}
		return hits[i].s.Line < hits[j].s.Line
	})
	out := make([]Symbol, 0, min(limit, len(hits)))
	for _, h := range hits {
		if len(out) == limit {
			break
		}
		out = append(out, h.s)
	}
	return out
}

// Relevant returns symbols named exactly like identifiers in text (a task
// description), for seeding the explorer and coder with where to look.
func (ix *Index) Relevant(text string, limit int) []Symbol {
	seen := map[string]bool{}
	var out []Symbol
	for _, w := range reIdent.FindAllString(text, -1) {
		if len(w) < 3 || stop[strings.ToLower(w)] || seen[w] {
			continue
		}
		seen[w] = true
		for _, s := range ix.Find(w, 5) {
			if strings.EqualFold(s.Name, w) || strings.EqualFold(lastPart(s.Name), w) {
				out = append(out, s)
				if len(out) == limit {
					return out
				}
			}
		}
	}
	return out
}

func lastPart(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[i+1:]
	}
	return name
}

// Format renders symbols one per line as "path:line kind name: sig".
func Format(syms []Symbol) string {
	var sb strings.Builder
	for _, s := range syms {
		sb.WriteString(s.Path + ":" + itoa(s.Line) + " " + s.Kind + " " + s.Name)
		if s.Sig != "" {
			sb.WriteString(": " + s.Sig)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// stop words never worth looking up as symbols.
var stop = map[string]bool{}

func init() {
	// Plain English only: code-ish words like "add" or "run" are often
	// real names, and a lookup only matches symbols that exist anyway.
	for _, w := range strings.Fields(`the and for that this with from into when then than should must
		not are was were has have also only please everywhere correctly function method class file
		files code it's its`) {
		stop[w] = true
	}
}

// InFile returns the symbols defined in one file, in file order.
func (ix *Index) InFile(rel string) []Symbol {
	ix.mu.RLock()
	defer ix.mu.RUnlock()
	if e := ix.Files[rel]; e != nil {
		return append([]Symbol(nil), e.Symbols...)
	}
	return nil
}
