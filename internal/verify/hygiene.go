package verify

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Hygiene checks the files a task created or changed against project
// conventions that have clear answers: no documentation files nobody
// asked for, no hard-coded secrets, no stray backup or scratch files,
// and tests named and placed the way the language expects. dirs lists
// every directory's files (relative paths) for placement checks.
func Hygiene(task string, created []string, changed map[string][]byte, allFiles []string) []string {
	var out []string
	wantsDocs := reDocsTask.MatchString(task)
	byDir := map[string][]string{}
	for _, f := range allFiles {
		byDir[path.Dir(f)] = append(byDir[path.Dir(f)], f)
	}
	for _, f := range created {
		base := strings.ToLower(path.Base(f))
		ext := path.Ext(base)
		switch {
		case (ext == ".md" || ext == ".rst" || ext == ".txt" && strings.Contains(base, "notes")) && !wantsDocs && !isNewProjectReadme(f, allFiles):
			out = append(out, fmt.Sprintf("%s: a documentation file the task did not ask for; delete it and put any needed explanation in your finish message", f))
		case reJunk.MatchString(base):
			out = append(out, fmt.Sprintf("%s: looks like a backup or scratch file; delete it", f))
		case strings.HasSuffix(base, "_test.go"):
			hasCode := false
			for _, g := range byDir[path.Dir(f)] {
				if strings.HasSuffix(g, ".go") && !strings.HasSuffix(g, "_test.go") {
					hasCode = true
				}
			}
			if !hasCode {
				out = append(out, fmt.Sprintf("%s: Go tests must sit in the same folder as the code they test", f))
			}
		case ext == ".py" && strings.Contains(base, "test") && !rePyTestName.MatchString(base) && !strings.HasPrefix(f, "tests/"):
			out = append(out, fmt.Sprintf("%s: Python test files should be named test_*.py (or *_test.py) so test runners find them", f))
		}
	}
	for f, content := range changed {
		if l, what := findSecret(content); l > 0 && !isTestFile(f) {
			out = append(out, fmt.Sprintf("%s line %d: looks like a hard-coded %s; read it from an environment variable or config instead", f, l, what))
		}
	}
	return out
}

var (
	reDocsTask   = regexp.MustCompile(`(?i)\b(readme|docs?|documentation|documented|markdown|\.md|changelog|guide|notes)\b`)
	reJunk       = regexp.MustCompile(`(?i)(\.bak|\.orig|\.old|\.tmp|\.swp|~)$|^(\.ds_store|untitled.*|scratch.*|temp\.\w+|tmp\.\w+)$`)
	rePyTestName = regexp.MustCompile(`^(test_.*|.*_test)\.py$|^conftest\.py$`)
)

// A README in a project that had no files before is fine.
func isNewProjectReadme(f string, all []string) bool {
	return strings.EqualFold(path.Base(f), "README.md") && path.Dir(f) == "." && len(all) <= 5
}

func isTestFile(f string) bool {
	b := strings.ToLower(path.Base(f))
	return strings.Contains(b, "test") || strings.Contains(f, "fixtures/") || strings.HasSuffix(b, ".example")
}

var secretPatterns = []struct {
	what string
	re   *regexp.Regexp
}{
	{"private key", regexp.MustCompile(`-----BEGIN (RSA |EC |OPENSSH |DSA )?PRIVATE KEY-----`)},
	{"AWS access key", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"API token", regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{20,}|ghp_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{40,}|xox[abprs]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{35})\b`)},
	{"password or secret", regexp.MustCompile(`(?i)\b(password|passwd|secret|api_?key|access_?token|auth_?token)\b["']?\s*[:=]\s*["'][^"'\s$<{]{8,}["']`)},
}

// findSecret returns the first line that looks like a credential.
func findSecret(content []byte) (int, string) {
	for i, line := range strings.Split(string(content), "\n") {
		if len(line) > 500 {
			continue
		}
		for _, p := range secretPatterns {
			if p.re.MatchString(line) && !strings.Contains(strings.ToLower(line), "example") {
				return i + 1, p.what
			}
		}
	}
	return 0, ""
}
