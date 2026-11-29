package index

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
)

var reIdent = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// pattern finds one kind of definition; group 1 is the name.
type pattern struct {
	kind string
	re   *regexp.Regexp
}

func p(kind, re string) pattern { return pattern{kind, regexp.MustCompile(re)} }

// Line-based patterns per language. They are deliberately simple: a
// missed symbol costs a fallback search, a bogus one costs nothing.
var langs = map[string][]pattern{
	"py": {
		p("class", `^\s*class\s+([A-Za-z_]\w*)`),
		p("func", `^\s*(?:async\s+)?def\s+([A-Za-z_]\w*)`),
	},
	"js": {
		p("class", `^\s*(?:export\s+)?(?:default\s+)?class\s+([A-Za-z_$][\w$]*)`),
		p("func", `^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?function\s*\*?\s*([A-Za-z_$][\w$]*)`),
		p("func", `^\s*(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*(?:async\s*)?(?:function|\([^)]*\)\s*=>|[A-Za-z_$][\w$]*\s*=>)`),
		p("interface", `^\s*(?:export\s+)?interface\s+([A-Za-z_$][\w$]*)`),
		p("type", `^\s*(?:export\s+)?type\s+([A-Za-z_$][\w$]*)\s*[=<]`),
		p("method", `^\s+(?:static\s+|async\s+|public\s+|private\s+|protected\s+|get\s+|set\s+)*([A-Za-z_$][\w$]*)\s*\([^)]*\)\s*(?::\s*[^{]+)?\{\s*$`),
	},
	"rs": {
		p("func", `^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:unsafe\s+)?fn\s+([A-Za-z_]\w*)`),
		p("type", `^\s*(?:pub(?:\([^)]*\))?\s+)?(?:struct|enum|trait|type|union)\s+([A-Za-z_]\w*)`),
		p("mod", `^\s*(?:pub\s+)?mod\s+([A-Za-z_]\w*)`),
	},
	"java": {
		p("class", `^\s*(?:(?:public|private|protected|abstract|final|static|sealed|data|open|internal)\s+)*(?:class|interface|enum|record|object)\s+([A-Za-z_]\w*)`),
		p("method", `^\s*(?:(?:public|private|protected|static|final|abstract|synchronized|override|suspend|async|virtual)\s+)+[\w<>\[\],.? ]+\s+([A-Za-z_]\w*)\s*\(`),
		p("func", `^\s*(?:(?:private|public|internal|suspend|override)\s+)*fun\s+(?:<[^>]+>\s*)?(?:[\w.]+\.)?([A-Za-z_]\w*)\s*\(`),
	},
	"rb": {
		p("class", `^\s*(?:class|module)\s+([A-Z]\w*)`),
		p("func", `^\s*def\s+(?:self\.)?([A-Za-z_]\w*[?!=]?)`),
	},
	"php": {
		p("class", `^\s*(?:abstract\s+|final\s+)?(?:class|interface|trait|enum)\s+([A-Za-z_]\w*)`),
		p("func", `^\s*(?:(?:public|private|protected|static|abstract|final)\s+)*function\s+&?([A-Za-z_]\w*)`),
	},
	"c": {
		p("type", `^\s*(?:typedef\s+)?(?:struct|enum|union|class)\s+([A-Za-z_]\w*)\s*[{:]`),
		p("func", `^[A-Za-z_][\w\s\*&:<>,]*?[\s\*&]([A-Za-z_][\w:]*)\s*\([^;]*$`),
	},
}

var extLang = map[string]string{
	".py": "py", ".js": "js", ".jsx": "js", ".mjs": "js", ".cjs": "js", ".ts": "js", ".tsx": "js",
	".rs": "rs", ".java": "java", ".kt": "java", ".kts": "java", ".cs": "java", ".scala": "java",
	".rb": "rb", ".php": "php", ".c": "c", ".h": "c", ".cc": "c", ".cpp": "c", ".hpp": "c", ".cxx": "c",
	".swift": "java", ".go": "go",
}

// keywords that the loose method/function patterns would otherwise
// mistake for names.
var notNames = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true,
	"return": true, "function": true, "else": true, "do": true, "try": true, "sizeof": true}

func supported(rel string) bool { return extLang[strings.ToLower(filepath.Ext(rel))] != "" }

func extract(rel string, src []byte) []Symbol {
	lang := extLang[strings.ToLower(filepath.Ext(rel))]
	if lang == "go" {
		return extractGo(rel, src)
	}
	pats := langs[lang]
	var out []Symbol
	for i, line := range strings.Split(string(src), "\n") {
		if len(line) > 300 {
			continue // minified or generated
		}
		for _, pt := range pats {
			m := pt.re.FindStringSubmatch(line)
			if m == nil || notNames[m[1]] {
				continue
			}
			out = append(out, Symbol{Name: m[1], Kind: pt.kind, Path: rel, Line: i + 1, Sig: sig(line)})
			break
		}
	}
	return out
}

// extractGo uses the real parser: exact names, methods qualified by their
// receiver type ("Agent.Run").
func extractGo(rel string, src []byte) []Symbol {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if f == nil {
		return nil
	}
	_ = err // a partial AST from a file with errors is still useful
	lines := strings.Split(string(src), "\n")
	line := func(pos token.Pos) (int, string) {
		n := fset.Position(pos).Line
		if n >= 1 && n <= len(lines) {
			return n, sig(lines[n-1])
		}
		return n, ""
	}
	var out []Symbol
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name, kind := d.Name.Name, "func"
			if d.Recv != nil && len(d.Recv.List) > 0 {
				if r := recvName(d.Recv.List[0].Type); r != "" {
					name, kind = r+"."+name, "method"
				}
			}
			n, s := line(d.Pos())
			out = append(out, Symbol{Name: name, Kind: kind, Path: rel, Line: n, Sig: s})
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch sp := spec.(type) {
				case *ast.TypeSpec:
					n, s := line(sp.Pos())
					out = append(out, Symbol{Name: sp.Name.Name, Kind: "type", Path: rel, Line: n, Sig: s})
				case *ast.ValueSpec:
					kind := "var"
					if d.Tok == token.CONST {
						kind = "const"
					}
					for _, id := range sp.Names {
						if id.Name == "_" {
							continue
						}
						n, s := line(id.Pos())
						out = append(out, Symbol{Name: id.Name, Kind: kind, Path: rel, Line: n, Sig: s})
					}
				}
			}
		}
	}
	return out
}

func recvName(e ast.Expr) string {
	switch t := e.(type) {
	case *ast.StarExpr:
		return recvName(t.X)
	case *ast.Ident:
		return t.Name
	case *ast.IndexExpr: // generic receiver T[K]
		return recvName(t.X)
	case *ast.IndexListExpr:
		return recvName(t.X)
	}
	return ""
}

func sig(line string) string {
	s := strings.TrimSpace(line)
	s = strings.TrimSuffix(s, "{")
	s = strings.TrimSpace(s)
	if len(s) > 120 {
		s = s[:119] + "…"
	}
	return s
}
