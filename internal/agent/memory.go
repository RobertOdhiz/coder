package agent

// Project memory: a short rolling log of finished tasks.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RobertOdhiz/coder/internal/config"
)

// Project memory: a short rolling log of finished tasks, fed into the
// system prompt so later sessions start with context but few tokens.
func (a *Agent) memoryPath() string { return filepath.Join(a.WS.Root, config.Dir, memoryFile) }

func (a *Agent) loadMemory() string {
	b, err := os.ReadFile(a.memoryPath())
	if err != nil {
		return ""
	}
	return truncate(string(b), 2048)
}

func (a *Agent) remember(task, summary string) {
	line := fmt.Sprintf("- %s: %s → %s", time.Now().Format("2006-01-02"), oneLine(task, 120), oneLine(summary, 200))
	var lines []string
	if b, err := os.ReadFile(a.memoryPath()); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "- ") {
				lines = append(lines, l)
			}
		}
	}
	lines = append(lines, line)
	if len(lines) > memoryEntries {
		lines = lines[len(lines)-memoryEntries:]
	}
	content := "# Recent work\n" + strings.Join(lines, "\n") + "\n"
	tmp := a.memoryPath() + ".tmp"
	if os.WriteFile(tmp, []byte(content), 0o644) == nil {
		os.Rename(tmp, a.memoryPath())
	}
}
