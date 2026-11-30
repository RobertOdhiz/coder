// Package sandbox runs the agent's shell commands so they cannot damage
// anything: an operating-system sandbox blocks the network and writes
// outside the project (macOS: sandbox-exec; Linux: bubblewrap when
// installed), and a source-file guard restores any project source or
// config file a command changes, deletes or creates. The guard works on
// every platform, so even without an OS sandbox commands cannot alter
// the user's code.
package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Kind names the isolation in use, for display.
type Kind string

const (
	None       Kind = "none"
	SandboxMac Kind = "sandbox-exec"
	Bubblewrap Kind = "bubblewrap"
)

// Policy describes what a sandboxed command may do.
type Policy struct {
	Root    string // project folder (absolute, symlinks resolved); writable
	Network bool   // allow outbound network
	Off     bool   // no OS sandbox (approved installs, or disabled in config)
}

// Available reports which OS sandbox this machine can use.
func Available() Kind {
	switch runtime.GOOS {
	case "darwin":
		if _, err := exec.LookPath("sandbox-exec"); err == nil {
			return SandboxMac
		}
	case "linux":
		if _, err := exec.LookPath("bwrap"); err == nil {
			return Bubblewrap
		}
	}
	return None
}

// Command builds the process for a shell command under the policy. With
// no OS sandbox available it is a plain shell; the source guard still
// applies.
func Command(ctx context.Context, p Policy, command string) (*exec.Cmd, Kind) {
	kind := Available()
	if p.Off {
		kind = None
	}
	switch kind {
	case SandboxMac:
		return exec.CommandContext(ctx, "sandbox-exec", "-p", macProfile(p), "/bin/sh", "-c", command), SandboxMac
	case Bubblewrap:
		return exec.CommandContext(ctx, "bwrap", bwrapArgs(p, command)...), Bubblewrap
	}
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/C", command), None
	}
	return exec.CommandContext(ctx, "sh", "-c", command), None
}

// writableCaches are tool caches under the home directory that builds
// and tests legitimately write to.
var writableCaches = []string{
	"Library/Caches", ".cache", "go/pkg", ".npm", ".yarn", ".pnpm-store", ".cargo/registry", ".cargo/git",
	".gradle/caches", ".m2/repository", ".nuget/packages",
}

func home() string {
	h, _ := os.UserHomeDir()
	if r, err := filepath.EvalSymlinks(h); err == nil {
		return r
	}
	return h
}

func sbplQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// macProfile is a Seatbelt (SBPL) profile: everything is allowed except
// network (localhost stays open for test servers) and file writes outside
// the project, temp folders and tool caches. .git and .coder stay
// read-only. In SBPL the last matching rule wins.
func macProfile(p Policy) string {
	var b strings.Builder
	b.WriteString("(version 1)(allow default)")
	if !p.Network {
		b.WriteString(`(deny network*)(allow network* (remote unix-socket))(allow network* (remote ip "localhost:*"))`)
	}
	b.WriteString("(deny file-write*)(allow file-write*")
	b.WriteString(" (subpath " + sbplQuote(p.Root) + ")")
	for _, d := range []string{"/private/tmp", "/private/var/folders", "/dev/null", "/dev/zero", "/dev/dtracehelper"} {
		b.WriteString(" (subpath " + sbplQuote(d) + ")")
	}
	b.WriteString(` (regex #"^/dev/(tty|fd/|stdout|stderr)")`)
	h := home()
	for _, c := range writableCaches {
		b.WriteString(" (subpath " + sbplQuote(filepath.Join(h, c)) + ")")
	}
	b.WriteString(")")
	b.WriteString("(deny file-write* (subpath " + sbplQuote(filepath.Join(p.Root, ".git")) + ") (subpath " + sbplQuote(filepath.Join(p.Root, ".coder")) + "))")
	return b.String()
}

// bwrapArgs mounts the whole system read-only, then the project, a fresh
// /tmp and the tool caches writable; .git and .coder read-only again.
func bwrapArgs(p Policy, command string) []string {
	args := []string{"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp",
		"--bind", p.Root, p.Root}
	h := home()
	for _, c := range writableCaches {
		d := filepath.Join(h, c)
		args = append(args, "--bind-try", d, d)
	}
	args = append(args, "--ro-bind-try", filepath.Join(p.Root, ".git"), filepath.Join(p.Root, ".git"),
		"--ro-bind-try", filepath.Join(p.Root, ".coder"), filepath.Join(p.Root, ".coder"),
		"--die-with-parent", "--chdir", p.Root)
	if !p.Network {
		args = append(args, "--unshare-net")
	}
	return append(args, "--", "/bin/sh", "-c", command)
}
