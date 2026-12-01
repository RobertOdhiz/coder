package agent

// Commands: every shell command the agents run goes through runCommand,
// which applies the sandbox (no network, no writes outside the project)
// and the source guard (project code a command changes is restored), and
// moves long commands to the background so nothing waits in a loop.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RobertOdhiz/coder/internal/config"
	"github.com/RobertOdhiz/coder/internal/sandbox"
)

// Variables so tests can shorten them.
var (
	autoBackground = 30 * time.Second // a command still running this long moves to the background
	jobTimeout     = 30 * time.Minute // limit for background jobs
	jobWait        = 60 * time.Second // how long check_job waits for a running job
)

// bgJob is a command running in the background.
type bgJob struct {
	job      *sandbox.Job
	snap     *sandbox.Snapshot
	restored []string  // protected files the guard put back (read under jobState.mu)
	settled  sync.Once // the guard runs exactly once after the job ends
}

// JobInfo describes a background job for the interface.
type JobInfo struct {
	ID       int
	Command  string
	Status   string // "running 1m20s", "exit 0 after 45s"
	Running  bool
	Failed   bool
	InfoPath string // progress file, rewritten every ~30s
	Restored []string
}

// jobState holds the agent's background jobs; it is shared with watcher
// goroutines and the interface, hence the lock.
type jobState struct {
	mu          sync.Mutex
	runner      *sandbox.Runner
	bg          map[int]*bgJob
	agentWrites map[string]time.Time // last time the agent itself changed each file
	detach      chan struct{}
	once        sync.Once
}

func (a *Agent) js() *jobState {
	a.jobs.once.Do(func() {
		a.jobs.bg = map[int]*bgJob{}
		a.jobs.agentWrites = map[string]time.Time{}
		a.jobs.detach = make(chan struct{}, 1)
		a.jobs.runner = &sandbox.Runner{
			Policy: sandbox.Policy{Root: a.WS.Root, Network: a.Config.SandboxNetwork},
			Dir:    filepath.Join(a.WS.Root, config.Dir, "jobs"),
		}
	})
	return &a.jobs
}

// Detach moves the command running in the foreground to the background
// (the interface's ctrl+g). It is safe to call at any time.
func (a *Agent) Detach() {
	select {
	case a.js().detach <- struct{}{}:
	default:
	}
}

// Jobs lists background jobs for display, oldest first.
func (a *Agent) Jobs() []JobInfo {
	s := a.js()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []JobInfo
	for _, b := range s.bg {
		code, err := b.job.Result()
		out = append(out, JobInfo{ID: b.job.ID, Command: b.job.Command, Status: b.job.Status(), Running: b.job.Running(),
			Failed: !b.job.Running() && (code != 0 || err != nil), InfoPath: b.job.InfoPath, Restored: b.restored})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// StopJobs ends all background jobs (when the session closes).
func (a *Agent) StopJobs() { a.js().runner.Close() }

// noteWrite records that the agent changed a file, so the source guard of
// a background job does not undo the agent's own work.
func (a *Agent) noteWrite(rel string) {
	s := a.js()
	s.mu.Lock()
	s.agentWrites[rel] = time.Now()
	s.mu.Unlock()
}

type runResult struct {
	out          string
	code         int
	err          error
	job          *sandbox.Job
	backgrounded bool
	restored     []string
	kind         sandbox.Kind
}

// runCommand runs a shell command safely. canBackground lets a long run
// continue in the background (the model's own commands); checks the
// tester relies on always wait. unsandboxed is for commands the user
// approved that need the network, such as package installs.
func (a *Agent) runCommand(ctx context.Context, command string, events chan<- Event, canBackground, unsandboxed bool) runResult {
	s := a.js()
	p := s.runner.Policy
	p.Off = unsandboxed || a.Config.NoSandbox
	var snap *sandbox.Snapshot
	if !p.Off {
		snap = sandbox.Take(a.WS.Root)
	}
	timeout := commandTimeout
	if canBackground {
		timeout = jobTimeout
	}
	job, err := s.runner.StartWith(p, command, timeout)
	if err != nil {
		return runResult{err: err}
	}
	// Drain a stale detach request from an earlier command.
	select {
	case <-s.detach:
	default:
	}
	var auto <-chan time.Time
	if canBackground {
		t := time.NewTimer(autoBackground)
		defer t.Stop()
		auto = t.C
	}
	select {
	case <-job.Done():
	case <-ctx.Done():
		job.Stop()
		<-job.Done()
		snap.Restore()
		return runResult{err: errors.New("interrupted"), job: job, kind: job.Kind}
	case <-s.detach:
		if canBackground {
			return a.background(job, snap, events)
		}
		<-job.Done()
	case <-auto:
		return a.background(job, snap, events)
	}
	r := runResult{job: job, kind: job.Kind, out: job.Output(12 * 1024), restored: snap.Restore()}
	r.code, r.err = job.Result()
	return r
}

func (a *Agent) background(job *sandbox.Job, snap *sandbox.Snapshot, events chan<- Event) runResult {
	s := a.js()
	b := &bgJob{job: job, snap: snap}
	s.mu.Lock()
	s.bg[job.ID] = b
	s.mu.Unlock()
	go func() { // apply the guard as soon as the job ends, even after the task
		<-job.Done()
		a.settle(b)
	}()
	events <- EvStatus{Text: fmt.Sprintf("job %d running in the background", job.ID)}
	return runResult{job: job, kind: job.Kind, backgrounded: true}
}

// settle applies a finished job's source guard once, leaving alone files
// the agent itself changed while the job ran. Concurrent callers (the
// job's watcher and check_job) all wait until it has been applied.
func (a *Agent) settle(b *bgJob) []string {
	s := a.js()
	b.settled.Do(func() {
		s.mu.Lock()
		writes := make(map[string]time.Time, len(s.agentWrites))
		for k, v := range s.agentWrites {
			writes[k] = v
		}
		s.mu.Unlock()
		restored := b.snap.RestoreExcept(func(rel string) bool {
			t, ok := writes[rel]
			return ok && t.After(b.job.Started)
		})
		s.mu.Lock()
		b.restored = restored
		s.mu.Unlock()
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), b.restored...)
}

func (a *Agent) bgJob(id int) *bgJob {
	s := a.js()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bg[id]
}

func (a *Agent) runningJobs() []*bgJob {
	s := a.js()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*bgJob
	for _, b := range s.bg {
		if b.job.Running() {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].job.ID < out[j].job.ID })
	return out
}

var rePermission = regexp.MustCompile(`(?i)(permission denied|operation not permitted|EACCES|must be run as root|requires root|are you root|sudo:|access is denied|elevated)`)

var reNetworkFail = regexp.MustCompile(`(?i)(dial tcp|could not resolve|name resolution|network is unreachable|operation not permitted.*(connect|socket)|getaddrinfo|ENOTFOUND|ECONNREFUSED|temporary failure in name)`)

// describeRun formats a finished command for the model.
func describeRun(r runResult, sandboxed bool) string {
	out := strings.TrimSpace(r.out)
	if out == "" {
		out = "(no output)"
	}
	res := fmt.Sprintf("exit code %d\n%s", r.code, out)
	if len(r.restored) > 0 {
		res += "\nNOTE: commands run in a sandbox and may not change project code. The command changed " +
			strings.Join(r.restored, ", ") + "; those files were restored. Make code changes with edit_file/write_file."
	}
	if sandboxed && r.code != 0 && reNetworkFail.MatchString(out) {
		res += "\nNOTE: the sandbox blocks network access. If this command must download something, use suggest_command so the user can run it in their own terminal."
	}
	if r.code != 0 && rePermission.MatchString(out) {
		res += "\nNOTE: this needs permissions you do not have. If it is really needed, use suggest_command so the user can run it (e.g. with sudo) in their own terminal."
	}
	return res
}

// backgroundNote tells the model a command moved to the background and
// how to continue without waiting in a loop.
func backgroundNote(j *sandbox.Job) string {
	return fmt.Sprintf("The command is still running after %s, so it continues in the background as job %d. "+
		"Its progress is written to %s every 30 seconds. Do other work that does not depend on it now; "+
		"when you need its result, call check_job with message %q (it waits up to a minute for the job).",
		j.Elapsed().Round(time.Second), j.ID, relPath(j.InfoPath), strconv.Itoa(j.ID))
}

func relPath(p string) string {
	if i := strings.Index(p, string(filepath.Separator)+config.Dir+string(filepath.Separator)); i >= 0 {
		return filepath.ToSlash(p[i+1:])
	}
	return p
}

var reDigits = regexp.MustCompile(`\d+`)

// checkJob waits (up to jobWait) for a background job and reports on it.
func (a *Agent) checkJob(ctx context.Context, which string) (string, error) {
	m := reDigits.FindString(which)
	id, _ := strconv.Atoi(m)
	b := a.bgJob(id)
	if b == nil {
		var ids []string
		for _, j := range a.Jobs() {
			ids = append(ids, strconv.Itoa(j.ID))
		}
		if len(ids) == 0 {
			return "", errors.New("there are no background jobs")
		}
		return "", fmt.Errorf("no job %q; background jobs: %s", which, strings.Join(ids, ", "))
	}
	t := time.NewTimer(jobWait)
	defer t.Stop()
	select {
	case <-b.job.Done():
	case <-t.C:
		return fmt.Sprintf("job %d is still %s. Latest output:\n%s\nContinue with other work, or finish and tell the user the job is still running (progress: %s).",
			b.job.ID, b.job.Status(), b.job.Tail(15), relPath(b.job.InfoPath)), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
	restored := a.settle(b)
	code, err := b.job.Result()
	if err != nil {
		return "", fmt.Errorf("job %d: %v", b.job.ID, err)
	}
	a.runCount++
	r := runResult{out: b.job.Output(12 * 1024), code: code, restored: restored}
	a.lastRun = fmt.Sprintf("$ %s\nexit code %d\n%s", b.job.Command, code, truncate(r.out, 1500))
	return fmt.Sprintf("job %d (%s) finished.\n", b.job.ID, b.job.Command) + describeRun(r, true), nil
}

// isInstall reports whether a command installs or removes packages; such
// commands need the network, so (once approved) they run unsandboxed.
func isInstall(cmd string) bool {
	f := strings.Fields(cmd)
	return len(f) > 1 && installVerbs[f[1]]
}
