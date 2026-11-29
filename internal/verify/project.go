package verify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Profile describes how to build and test a project.
type Profile struct {
	Commands []string // run in order before a task is accepted; stop at the first failure
	Hints    []string // facts for the coder, e.g. which test framework is usable
}

var (
	rePyTestFile = regexp.MustCompile(`(^|/)(test_[^/]*|[^/]*_test)\.py$`)
	rePyTestFunc = regexp.MustCompile(`(?m)^def test_`)
)

// Detect inspects the project files (relative paths) and returns its
// build and test commands. It is cheap and is re-run at the end of a task,
// since the task may have added tests.
func (c *Checker) Detect(files []string) Profile {
	var p Profile
	has := map[string]bool{}
	var pyFiles, pyTests []string
	for _, f := range files {
		has[f] = true
		if strings.HasSuffix(f, ".py") {
			pyFiles = append(pyFiles, f)
			if rePyTestFile.MatchString(f) {
				pyTests = append(pyTests, f)
			}
		}
	}

	if has["go.mod"] {
		p.Commands = append(p.Commands, "go build ./...", "go test ./...")
		if mod := c.goModule(); mod != "" {
			p.Hints = append(p.Hints, "Go: the module path is `"+mod+"`, so a package in folder `x` is imported as `"+mod+"/x`. "+
				"Put tests in the same package as the code (file x_test.go in the same folder, same `package` line) so they need no import.")
		}
	}
	if has["Cargo.toml"] {
		p.Commands = append(p.Commands, "cargo test")
	}
	if has["package.json"] {
		if script := c.npmTest(); script != "" {
			p.Commands = append(p.Commands, "npm test")
		} else if c.hasNode() {
			p.Hints = append(p.Hints, "JavaScript: no test runner is configured. Do not add one (no jest/mocha, no package.json changes); "+
				"check your code with a one-off `node -e \"...\"` command instead.")
		}
		if has["tsconfig.json"] && exists(filepath.Join(c.Root, "node_modules", ".bin", "tsc")) {
			p.Commands = append(p.Commands, "npx tsc --noEmit")
		}
	}

	if len(pyFiles) > 0 && c.Python() != "" {
		py := c.Python()
		if c.HasPytest() {
			p.Hints = append(p.Hints, "Python tests: pytest is installed; run them with `"+py+" -m pytest -q`.")
			if len(pyTests) > 0 {
				p.Commands = append(p.Commands, py+" -m pytest -v")
			}
		} else {
			p.Hints = append(p.Hints, "Python tests: pytest is NOT installed. Write tests with the unittest module "+
				"(classes extending unittest.TestCase) and run them with `"+py+" -m unittest discover -v -p \"*test*.py\"`. "+
				"Do not add new dependencies.")
			if len(pyTests) > 0 {
				p.Commands = append(p.Commands, py+` -m unittest discover -v -p "*test*.py"`)
				for _, t := range pyTests {
					if c.pytestStyle(t) {
						p.Hints = append(p.Hints, t+" uses bare pytest-style test functions, which unittest will not run.")
					}
				}
			}
		}
	}
	return p
}

// npmTest returns package.json's test script unless it is npm's
// placeholder that always fails.
func (c *Checker) npmTest() string {
	b, err := os.ReadFile(filepath.Join(c.Root, "package.json"))
	if err != nil {
		return ""
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if json.Unmarshal(b, &pkg) != nil {
		return ""
	}
	s := pkg.Scripts["test"]
	if strings.Contains(s, "no test specified") {
		return ""
	}
	return s
}

func (c *Checker) pytestStyle(rel string) bool {
	b, err := os.ReadFile(filepath.Join(c.Root, rel))
	if err != nil {
		return false
	}
	return rePyTestFunc.Match(b) && !strings.Contains(string(b), "unittest")
}

// ScriptRunsNoTests reports whether command runs a Python test file
// directly that only defines pytest-style functions, which executes
// nothing and proves nothing.
func (c *Checker) ScriptRunsNoTests(command string) (string, bool) {
	f := strings.Fields(command)
	if len(f) != 2 || !strings.HasPrefix(filepath.Base(f[0]), "python") || !strings.HasSuffix(f[1], ".py") {
		return "", false
	}
	b, err := os.ReadFile(filepath.Join(c.Root, filepath.FromSlash(f[1])))
	if err != nil || !rePyTestFunc.Match(b) {
		return "", false
	}
	if strings.Contains(string(b), "__main__") {
		return "", false
	}
	return f[1], true
}

var reModule = regexp.MustCompile(`(?m)^module\s+(\S+)`)

func (c *Checker) goModule() string {
	b, err := os.ReadFile(filepath.Join(c.Root, "go.mod"))
	if err != nil {
		return ""
	}
	if m := reModule.FindSubmatch(b); m != nil {
		return string(m[1])
	}
	return ""
}

func (c *Checker) hasNode() bool { c.probe(); return c.node != "" }

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
