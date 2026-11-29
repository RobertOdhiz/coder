package workspace

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"time"
)

// MaxOutput caps captured command output; head and tail are kept since
// errors usually appear at the end.
const MaxOutput = 12 * 1024

// Run executes a shell command in the project root with a timeout.
func (w *Workspace) Run(ctx context.Context, command string, timeout time.Duration) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", command)
	}
	cmd.Dir = w.Root
	setProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	var buf capBuffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	code := 0
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	out := buf.String()
	if ctx.Err() == context.DeadlineExceeded {
		return out, code, fmt.Errorf("command timed out after %s", timeout)
	}
	if _, isExit := err.(*exec.ExitError); isExit {
		err = nil // non-zero exit is reported via code, not as a failure to run
	}
	return out, code, err
}

// capBuffer keeps the first and last MaxOutput/2 bytes.
type capBuffer struct {
	head, tail bytes.Buffer
	dropped    int
}

func (c *capBuffer) Write(p []byte) (int, error) {
	n := len(p)
	half := MaxOutput / 2
	if room := half - c.head.Len(); room > 0 {
		k := min(room, len(p))
		c.head.Write(p[:k])
		p = p[k:]
	}
	if len(p) > 0 {
		c.tail.Write(p)
		if over := c.tail.Len() - half; over > 0 {
			c.dropped += over
			b := c.tail.Bytes()[over:]
			nb := make([]byte, len(b))
			copy(nb, b)
			c.tail.Reset()
			c.tail.Write(nb)
		}
	}
	return n, nil
}

func (c *capBuffer) String() string {
	if c.dropped == 0 {
		return c.head.String() + c.tail.String()
	}
	return fmt.Sprintf("%s\n… [%d bytes omitted] …\n%s", c.head.String(), c.dropped, c.tail.String())
}
