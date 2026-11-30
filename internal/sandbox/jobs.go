package sandbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ProgressEvery is how often a running job's progress file is rewritten.
const ProgressEvery = 30 * time.Second

// Job is one shell command running under the sandbox. Its full output
// goes to a log file and a short progress file is rewritten periodically,
// so a long command can run in the background while other work goes on.
type Job struct {
	ID       int
	Command  string
	Started  time.Time
	Kind     Kind
	LogPath  string // full output
	InfoPath string // short progress summary

	done     chan struct{}
	mu       sync.Mutex
	tail     []string // last lines of output
	partial  string
	code     int
	err      error
	finished time.Time
	cancel   context.CancelFunc
}

const tailLines = 40

// Done is closed when the job ends.
func (j *Job) Done() <-chan struct{} { return j.done }

// Result returns the exit code and error once the job has ended.
func (j *Job) Result() (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.code, j.err
}

// Running reports whether the job is still going.
func (j *Job) Running() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.finished.IsZero()
}

// Elapsed is the run time so far (or in total once finished).
func (j *Job) Elapsed() time.Duration {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.finished.IsZero() {
		return j.finished.Sub(j.Started)
	}
	return time.Since(j.Started)
}

// Tail returns the last n lines of output.
func (j *Job) Tail(n int) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	lines := j.tail
	if j.partial != "" {
		lines = append(append([]string{}, lines...), j.partial)
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Output returns the full captured output, capped at max bytes (head and
// tail kept).
func (j *Job) Output(max int) string {
	b, err := os.ReadFile(j.LogPath)
	if err != nil {
		return j.Tail(tailLines)
	}
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max/3]) + fmt.Sprintf("\n… [%d bytes omitted, full log: %s] …\n", len(b)-max, j.LogPath) + string(b[len(b)-(max-max/3):])
}

// Stop kills the job.
func (j *Job) Stop() { j.cancel() }

// Write implements io.Writer for the command's stdout and stderr.
func (j *Job) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	s := j.partial + string(p)
	lines := strings.Split(s, "\n")
	j.partial = lines[len(lines)-1]
	j.tail = append(j.tail, lines[:len(lines)-1]...)
	if len(j.tail) > tailLines {
		j.tail = j.tail[len(j.tail)-tailLines:]
	}
	return len(p), nil
}

// Status is a one-line summary: "running 2m10s", "exit 0 after 45s".
func (j *Job) Status() string {
	if j.Running() {
		return "running " + j.Elapsed().Round(time.Second).String()
	}
	code, err := j.Result()
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("exit %d after %s", code, j.Elapsed().Round(time.Second))
}

func (j *Job) writeInfo() {
	info := fmt.Sprintf("command: %s\nstarted: %s\nstatus:  %s\nsandbox: %s\nlog:     %s\n\n--- last output ---\n%s\n",
		j.Command, j.Started.Format(time.TimeOnly), j.Status(), j.Kind, j.LogPath, j.Tail(20))
	tmp := j.InfoPath + ".tmp"
	if os.WriteFile(tmp, []byte(info), 0o644) == nil {
		os.Rename(tmp, j.InfoPath)
	}
}

// Runner starts jobs for one project. Jobs that outlive the session are
// stopped by Close.
type Runner struct {
	Policy Policy
	Dir    string // where logs and progress files go (.coder/jobs)

	mu     sync.Mutex
	next   int
	jobs   []*Job
	prefix string // per-session file name prefix, so sessions don't overwrite each other
}

// Start launches command under the runner's policy. It returns at once;
// use Done to wait.
func (r *Runner) Start(command string, timeout time.Duration) (*Job, error) {
	return r.StartWith(r.Policy, command, timeout)
}

// StartWith launches command under policy p.
func (r *Runner) StartWith(p Policy, command string, timeout time.Duration) (*Job, error) {
	if err := os.MkdirAll(r.Dir, 0o755); err != nil {
		return nil, err
	}
	r.prune()
	r.mu.Lock()
	r.next++
	id := r.next
	if r.prefix == "" {
		r.prefix = time.Now().Format("20060102-150405")
	}
	prefix := r.prefix
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd, kind := Command(ctx, p, command)
	cmd.Dir = p.Root
	setProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	j := &Job{ID: id, Command: command, Started: time.Now(), Kind: kind,
		LogPath:  filepath.Join(r.Dir, fmt.Sprintf("%s-job%d.log", prefix, id)),
		InfoPath: filepath.Join(r.Dir, fmt.Sprintf("%s-job%d.txt", prefix, id)),
		done:     make(chan struct{}), cancel: cancel}
	logf, err := os.Create(j.LogPath)
	if err != nil {
		cancel()
		return nil, err
	}
	w := &tee{a: logf, b: j}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		logf.Close()
		cancel()
		return nil, err
	}
	r.mu.Lock()
	r.jobs = append(r.jobs, j)
	r.mu.Unlock()
	j.writeInfo()

	go func() { // periodic progress file while running
		t := time.NewTicker(ProgressEvery)
		defer t.Stop()
		for {
			select {
			case <-j.done:
				return
			case <-t.C:
				j.writeInfo()
			}
		}
	}()
	go func() {
		err := cmd.Wait()
		logf.Close()
		j.mu.Lock()
		j.finished = time.Now()
		if cmd.ProcessState != nil {
			j.code = cmd.ProcessState.ExitCode()
		}
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			j.err = fmt.Errorf("timed out after %s", timeout)
		case ctx.Err() != nil:
			j.err = fmt.Errorf("stopped")
		case err != nil && cmd.ProcessState == nil:
			j.err = err
		}
		j.mu.Unlock()
		cancel()
		j.writeInfo() // final status, before anyone waiting reads it
		close(j.done)
	}()
	return j, nil
}

// keepLogs is how many job logs and progress files are kept.
const keepLogs = 50

// prune deletes the oldest job files beyond keepLogs (by modification
// time), so .coder/jobs does not grow forever.
func (r *Runner) prune() {
	ents, err := os.ReadDir(r.Dir)
	if err != nil || len(ents) <= 2*keepLogs {
		return
	}
	type f struct {
		name string
		mod  time.Time
	}
	var fs []f
	for _, e := range ents {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			fs = append(fs, f{e.Name(), info.ModTime()})
		}
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].mod.After(fs[j].mod) })
	for _, x := range fs[min(len(fs), 2*keepLogs):] {
		os.Remove(filepath.Join(r.Dir, x.name))
	}
}

// Jobs lists all jobs started this session, oldest first.
func (r *Runner) Jobs() []*Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*Job(nil), r.jobs...)
}

// Get returns job id, or nil.
func (r *Runner) Get(id int) *Job {
	for _, j := range r.Jobs() {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// Close stops every running job.
func (r *Runner) Close() {
	for _, j := range r.Jobs() {
		if j.Running() {
			j.Stop()
		}
	}
}

type tee struct {
	a *os.File
	b *Job
}

func (t *tee) Write(p []byte) (int, error) {
	t.a.Write(p)
	return t.b.Write(p)
}
