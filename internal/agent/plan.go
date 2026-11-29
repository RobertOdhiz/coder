package agent

import (
	"regexp"
	"strings"
)

// PlanItem is one checklist entry the coder maintains via update_plan.
type PlanItem struct {
	Text string
	Done bool
}

const maxPlanItems = 15

var planLine = regexp.MustCompile(`^\s*(?:[-*]|\d+[.)])?\s*\[( |x|X)\]\s*(.+?)\s*$`)

// parsePlan reads a markdown-style checklist. Lines without a checkbox
// count as pending items, since small models often omit them.
func parsePlan(s string) []PlanItem {
	var items []PlanItem
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if m := planLine.FindStringSubmatch(l); m != nil {
			items = append(items, PlanItem{Text: m[2], Done: m[1] != " "})
		} else {
			t := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "-*0123456789.) "))
			if t != "" {
				items = append(items, PlanItem{Text: t})
			}
		}
		if len(items) == maxPlanItems {
			break
		}
	}
	return items
}

func formatPlan(items []PlanItem) string {
	var sb strings.Builder
	for _, it := range items {
		if it.Done {
			sb.WriteString("- [x] ")
		} else {
			sb.WriteString("- [ ] ")
		}
		sb.WriteString(it.Text)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func openItems(items []PlanItem) []string {
	var out []string
	for _, it := range items {
		if !it.Done {
			out = append(out, it.Text)
		}
	}
	return out
}
