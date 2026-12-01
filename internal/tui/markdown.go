package tui

import (
	"regexp"
	"strings"
	"sync"

	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/ansi"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
)

// Answers are rendered as full markdown (headings, nested lists, tables,
// syntax-highlighted code blocks, folder trees) with glamour, in coder's
// own palette. Rendering is cached: the transcript is redrawn often.

var (
	mdMu        sync.Mutex
	mdRenderers = map[int]*glamour.TermRenderer{}
	mdCache     = map[string]string{}
	mdDark      *bool
	reANSI      = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	reTrailPad  = regexp.MustCompile(`(?:\x1b\[[0-9;]*m| )+$`)
)

func isDark() bool {
	if mdDark == nil {
		d := lipgloss.HasDarkBackground()
		mdDark = &d
	}
	return *mdDark
}

func hex(c lipgloss.AdaptiveColor) *string {
	s := c.Light
	if isDark() {
		s = c.Dark
	}
	return &s
}

func ptr[T any](v T) *T { return &v }

// mdStyle adapts glamour's default style to coder's palette: no document
// margin (the transcript indents answers itself), headings without "#"
// marks in the accent colour, inline code in cyan.
func mdStyle() ansi.StyleConfig {
	s := styles.LightStyleConfig
	if isDark() {
		s = styles.DarkStyleConfig
	}
	s.Document = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cText)}, Margin: ptr(uint(0))}
	s.Paragraph = ansi.StyleBlock{}
	s.Heading = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{BlockSuffix: "\n", Color: hex(cAccent), Bold: ptr(true)}}
	s.H1 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cAccent), Bold: ptr(true), Underline: ptr(true)}}
	s.H2 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cAccent), Bold: ptr(true)}}
	s.H3 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cText), Bold: ptr(true)}}
	s.H4 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cText), Bold: ptr(true)}}
	s.H5 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cMuted), Bold: ptr(true)}}
	s.H6 = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cMuted)}}
	s.Strong = ansi.StylePrimitive{Bold: ptr(true)}
	s.Code = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cCyan)}}
	s.CodeBlock.Margin = ptr(uint(2))
	s.Link = ansi.StylePrimitive{Color: hex(cBlue), Underline: ptr(true)}
	s.LinkText = ansi.StylePrimitive{Color: hex(cBlue), Bold: ptr(true)}
	s.BlockQuote = ansi.StyleBlock{StylePrimitive: ansi.StylePrimitive{Color: hex(cMuted)}, Indent: ptr(uint(1)), IndentToken: ptr("│ ")}
	s.HorizontalRule = ansi.StylePrimitive{Color: hex(cFaint), Format: "\n" + strings.Repeat("─", 24) + "\n"}
	s.Item = ansi.StylePrimitive{BlockPrefix: "• "}
	s.Table.StylePrimitive = ansi.StylePrimitive{Color: hex(cText)}
	return s
}

// renderMarkdown renders an answer at width w. The coder's report
// sections ("**Not done:** …") keep their own colours.
func renderMarkdown(text string, w int) string {
	w = max(w, 20)
	body, sections := splitReport(strings.TrimSpace(text))
	out := renderGlamour(body, w)
	if sections != "" {
		if out != "" {
			out += "\n\n"
		}
		out += renderReport(sections, w)
	}
	return out
}

// splitReport separates the answer from the report sections appended
// after it.
func splitReport(text string) (string, string) {
	cut := -1
	for name := range reportLabels {
		p := "**" + name + ":**"
		i := strings.Index(text, "\n\n"+p)
		if strings.HasPrefix(text, p) {
			i = 0
		}
		if i >= 0 && (cut < 0 || i < cut) {
			cut = i
		}
	}
	if cut < 0 {
		return text, ""
	}
	return strings.TrimSpace(text[:cut]), strings.TrimSpace(text[cut:])
}

func renderGlamour(text string, w int) string {
	if text == "" {
		return ""
	}
	mdMu.Lock()
	defer mdMu.Unlock()
	key := string(rune(w)) + "\x00" + text
	if s, ok := mdCache[key]; ok {
		return s
	}
	r := mdRenderers[w]
	if r == nil {
		var err error
		r, err = glamour.NewTermRenderer(glamour.WithStyles(mdStyle()), glamour.WithWordWrap(w), glamour.WithEmoji())
		if err != nil {
			return renderReport(text, w)
		}
		mdRenderers[w] = r
	}
	s, err := r.Render(strings.ReplaceAll(text, "\t", "    "))
	if err != nil {
		return renderReport(text, w)
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		// glamour pads every line to the wrap width with styled spaces.
		lines[i] = reTrailPad.ReplaceAllString(l, "\x1b[0m")
	}
	// No more than one blank line in a row.
	var kept []string
	blank := 0
	for _, l := range lines {
		if strings.TrimSpace(reANSI.ReplaceAllString(l, "")) == "" {
			if blank++; blank > 1 {
				continue
			}
			l = ""
		} else {
			blank = 0
		}
		kept = append(kept, l)
	}
	s = strings.Trim(strings.Join(kept, "\n"), "\n")
	if len(mdCache) > 200 {
		mdCache = map[string]string{}
	}
	mdCache[key] = s
	return s
}
