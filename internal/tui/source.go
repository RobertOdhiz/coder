package tui

import (
	"regexp"
	"strings"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/charmbracelet/x/ansi"

	"github.com/RobertOdhiz/coder/internal/agent"
)

var sourceLinePrefix = regexp.MustCompile(`^[ ]*[0-9]+\| `)

func renderStepOutput(it item, width int) string {
	text := strings.ReplaceAll(strings.TrimRight(it.detail, "\n"), "\t", "    ")
	if it.tool == agent.ToolRead && !it.resultBad {
		if source, ok := highlightSource(it.path, text); ok {
			return ansi.Hardwrap(source, max(1, width), true)
		}
	}
	return sText.Width(max(1, width)).Render(text)
}

// Lex the source without line numbers so multiline strings and comments
// retain their syntax, then restore the original line numbers.
func highlightSource(path, text string) (string, bool) {
	lexer := lexers.Match(path)
	if lexer == nil {
		return "", false
	}
	lines := strings.Split(ansi.Strip(text), "\n")
	prefixes := make([]string, len(lines))
	for i, line := range lines {
		prefix := sourceLinePrefix.FindString(line)
		prefixes[i] = prefix
		lines[i] = strings.TrimPrefix(line, prefix)
	}
	tokens, err := lexer.Tokenise(nil, strings.Join(lines, "\n")+"\n")
	if err != nil {
		return "", false
	}

	var styled strings.Builder
	for token := tokens(); token != chroma.EOF; token = tokens() {
		style := sText
		switch {
		case token.Type.InCategory(chroma.Keyword):
			style = sBlue.Bold(true)
		case token.Type.InCategory(chroma.LiteralString):
			style = sGreen
		case token.Type.InCategory(chroma.LiteralNumber), token.Type.InCategory(chroma.Operator):
			style = sCyan
		case token.Type.InCategory(chroma.Comment):
			style = sThought
		}
		for i, line := range strings.Split(token.Value, "\n") {
			if i > 0 {
				styled.WriteByte('\n')
			}
			styled.WriteString(style.Render(line))
		}
	}
	rendered := strings.Split(strings.TrimSuffix(styled.String(), "\n"), "\n")
	if len(rendered) != len(prefixes) {
		return "", false
	}
	for i := range rendered {
		rendered[i] = sDim.Render(prefixes[i]) + rendered[i]
	}
	return strings.Join(rendered, "\n"), true
}
