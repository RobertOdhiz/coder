package main

// task is one benchmark case: a tiny project, a request, and a hidden
// check that decides pass/fail. Checks run after the agent finishes and
// may add their own test files, so the agent can't just satisfy them by
// editing the check.
type task struct {
	name   string
	prompt string
	files  map[string]string
	check  string // shell command run in the project; exit 0 = pass
}

// mediumProject is big enough that the coder does not get every file in
// its prompt, so the explorer and the symbol index have to find the bug.
func mediumProject() map[string]string {
	files := map[string]string{
		"shop/__init__.py": "",
		"shop/pricing.py": `"""Price calculations."""

TAX_RATE = 0.16


def subtotal(items):
    """Sum of price * quantity for each (price, quantity) pair."""
    return sum(price * qty for price, qty in items)


def apply_discount(amount, percent):
    """Reduce amount by percent (0-100)."""
    return amount - amount * percent


def with_tax(amount):
    return round(amount * (1 + TAX_RATE), 2)
`,
	}
	for _, name := range []string{"users", "orders", "inventory", "shipping", "emails", "reports", "auth", "search", "reviews", "coupons", "payments", "cart", "audit"} {
		files["shop/"+name+".py"] = "\"\"\"The " + name + " module.\"\"\"\n\n\ndef " + name + "_summary(rows):\n    return {\"count\": len(rows)}\n\n\ndef " + name + "_by_id(rows, key):\n    return next((r for r in rows if r.get(\"id\") == key), None)\n"
	}
	return files
}

var tasks = []task{
	{
		name:   "py-fix-bug",
		prompt: "the add function in calc.py is wrong, fix it",
		files: map[string]string{
			"calc.py": "def add(a, b):\n    return a - b\n\n\ndef mul(a, b):\n    return a * b\n",
		},
		check: `python3 -c "from calc import add, mul; assert add(2, 3) == 5 and add(-1, 1) == 0 and mul(2, 3) == 6"`,
	},
	{
		name:   "py-add-function",
		prompt: "add a function is_palindrome(s) to text.py that returns True if s reads the same backwards, ignoring case, spaces and punctuation",
		files: map[string]string{
			"text.py": "def shout(s):\n    return s.upper() + \"!\"\n",
		},
		check: `python3 -c "
from text import is_palindrome, shout
assert is_palindrome('A man, a plan, a canal: Panama')
assert is_palindrome('racecar')
assert not is_palindrome('hello')
assert is_palindrome('')
assert shout('hi') == 'HI!'
"`,
	},
	{
		name:   "go-fix-test",
		prompt: "go test fails, find the bug and fix it",
		files: map[string]string{
			"go.mod": "module example.com/stats\n\ngo 1.21\n",
			"stats.go": `package stats

// Sum returns the sum of xs.
func Sum(xs []int) int {
	total := 0
	for i := 0; i < len(xs)-1; i++ {
		total += xs[i]
	}
	return total
}

// Max returns the largest value in xs, or 0 if xs is empty.
func Max(xs []int) int {
	if len(xs) == 0 {
		return 0
	}
	m := xs[0]
	for _, x := range xs[1:] {
		if x > m {
			m = x
		}
	}
	return m
}
`,
			"stats_test.go": `package stats

import "testing"

func TestSum(t *testing.T) {
	if got := Sum([]int{1, 2, 3}); got != 6 {
		t.Fatalf("Sum = %d, want 6", got)
	}
}

func TestMax(t *testing.T) {
	if got := Max([]int{3, 9, 2}); got != 9 {
		t.Fatalf("Max = %d, want 9", got)
	}
}
`,
		},
		check: `go test ./... && grep -q "TestSum" stats_test.go`,
	},
	{
		name:   "go-add-feature",
		prompt: "add a Reverse(s string) string function to the strutil package; it must handle unicode correctly",
		files: map[string]string{
			"go.mod":          "module example.com/strutil\n\ngo 1.21\n",
			"strutil/case.go": "// Package strutil has small string helpers.\npackage strutil\n\nimport \"strings\"\n\n// Shout upper-cases s.\nfunc Shout(s string) string { return strings.ToUpper(s) }\n",
		},
		check: `cat > strutil/zz_hidden_test.go <<'EOF'
package strutil

import "testing"

func TestHiddenReverse(t *testing.T) {
	for in, want := range map[string]string{"abc": "cba", "": "", "héllo": "olléh", "日本語": "語本日"} {
		if got := Reverse(in); got != want {
			t.Fatalf("Reverse(%q) = %q, want %q", in, got, want)
		}
	}
}
EOF
go test ./...`,
	},
	{
		name:   "py-rename",
		prompt: "rename the function get_user to fetch_user everywhere",
		files: map[string]string{
			"users.py": "USERS = {1: \"ann\", 2: \"bob\"}\n\n\ndef get_user(uid):\n    return USERS.get(uid)\n",
			"app.py":   "from users import get_user\n\n\ndef greet(uid):\n    name = get_user(uid)\n    return f\"hello {name}\"\n",
		},
		check: `! grep -rn "get_user" --include=*.py . && python3 -c "from app import greet; from users import fetch_user; assert greet(1) == 'hello ann' and fetch_user(2) == 'bob'"`,
	},
	{
		name:   "js-add-export",
		prompt: "add a slugify(text) function to strings.js that lowercases, trims, replaces runs of non-alphanumeric characters with a single dash and strips leading/trailing dashes; export it like the others",
		files: map[string]string{
			"package.json": "{\n  \"name\": \"strs\",\n  \"version\": \"1.0.0\",\n  \"type\": \"commonjs\"\n}\n",
			"strings.js":   "function capitalize(s) {\n  return s.charAt(0).toUpperCase() + s.slice(1);\n}\n\nmodule.exports = { capitalize };\n",
		},
		check: `node -e "
const s = require('./strings.js');
const eq = (a, b) => { if (a !== b) { console.error(JSON.stringify(a), '!=', JSON.stringify(b)); process.exit(1); } };
eq(s.slugify('Hello World'), 'hello-world');
eq(s.slugify('  Go & Rust!! '), 'go-rust');
eq(s.slugify('a--b'), 'a-b');
eq(s.capitalize('x'), 'X');
"`,
	},
	{
		name:   "py-write-tests",
		prompt: "write unit tests for bank.py in test_bank.py using the unittest module, covering deposits, withdrawals and the insufficient funds error",
		files: map[string]string{
			"bank.py": `class InsufficientFunds(Exception):
    pass


class Account:
    def __init__(self, balance=0):
        self.balance = balance

    def deposit(self, amount):
        if amount <= 0:
            raise ValueError("amount must be positive")
        self.balance += amount

    def withdraw(self, amount):
        if amount > self.balance:
            raise InsufficientFunds()
        self.balance -= amount
`,
		},
		check: `python3 -m unittest test_bank -v 2>&1 | tee /dev/stderr | grep -qE "^Ran ([3-9]|[1-9][0-9]+) tests" && python3 -m unittest test_bank`,
	},
	{
		name:   "py-find-and-fix",
		prompt: "apply_discount gives wrong results: apply_discount(200, 10) should be 180. fix it",
		files:  mediumProject(),
		check: `python3 -c "
from shop.pricing import apply_discount, subtotal, with_tax
assert apply_discount(200, 10) == 180, apply_discount(200, 10)
assert apply_discount(50, 0) == 50
assert subtotal([(2, 3)]) == 6 and with_tax(100) == 116.0
"`,
	},
	{
		name:   "py-validate-input",
		prompt: "parse_age in forms.py crashes on bad input; make it return None for anything that isn't a whole number between 0 and 150",
		files: map[string]string{
			"forms.py": "def parse_age(value):\n    return int(value)\n",
		},
		check: `python3 -c "
from forms import parse_age
assert parse_age('42') == 42
assert parse_age(' 7 ') == 7
for bad in ['abc', '', '-1', '151', '4.5', None]:
    assert parse_age(bad) is None, bad
"`,
	},
}
