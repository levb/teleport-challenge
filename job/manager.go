//go:build linux

// Package job runs jobs on Linux. A job is a process and everything it starts, confined in
// a cgroup of its own and run under a uid of its own. Any number of readers can stream a
// job's output from the start. Jobs and their output are kept in memory and in unlinked
// files (deleted from their directory, so only the open descriptor keeps them) until the
// server process exits.
package job

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/levb/job-worker/cgroup"
	"github.com/levb/job-worker/output"
)

const (
	defaultKillGrace = 5 * time.Second // between SIGTERM and the kill

	// outputDir holds the unlinked output files. /var/tmp is usually on disk; /tmp is
	// often tmpfs, a filesystem in RAM, which would hold every job's output in memory.
	outputDir = "/var/tmp"
	outputCap = 1 << 30 // 1 GiB

	// Each job runs as its own uid, uidBase+n with n < uidCount, with the same number as
	// its gid and no supplementary groups. The range sits above /etc/passwd accounts and
	// the usual /etc/subuid ranges (the uids given to rootless containers). A uid that a
	// job ran under is never reused while the Manager runs, and Start fails with ErrNoUIDs
	// once all are used. A Start whose spawn fails gives its uid back, since no job code
	// ran under it.
	//
	// Why: as root the job could undo every limit. As an unprivileged uid of its own it
	// cannot write its cgroup's files or move out of it (both root-owned), signal or
	// ptrace the server or another job, or read the server's keys and the output files
	// (root-only). Jobs are not otherwise isolated; see "Isolation" in the design.
	uidBase  = 0x70000000
	uidCount = 1 << 16
)

// State is the state of a job.
type State int

// The states of a job. A job is Running until its main process exits; the way it exited
// fixes the state for good.
const (
	Running  State = iota
	Exited         // exited on its own
	Signaled       // killed by a signal the Manager did not send, such as an OOM kill
	Stopped        // ended by Stop or Shutdown within the grace period
	Killed         // killed by the Manager when the grace period ran out
)

// Status describes a job.
type Status struct {
	Owner string
	State State
	// ExitCode is the main process's exit code once it has exited: -1 if a signal killed
	// it or its exit status is unknown.
	ExitCode int
	// Signal is the signal that killed the main process, or 0.
	Signal         int
	Started, Ended time.Time // Ended is zero while the job runs
}

var (
	// ErrNotFound means there is no job with the ID.
	ErrNotFound = errors.New("job not found")
	// ErrEnded is returned by Stop for a job that has ended.
	ErrEnded = errors.New("job ended")
	// ErrInvalid means Start cannot run the request: no owner, no argv, a relative path,
	// a NUL byte, or a binary the job's uid cannot execute.
	ErrInvalid = errors.New("invalid job")
	// ErrShutdown is returned by Start and Shutdown once Shutdown has begun.
	ErrShutdown = errors.New("job manager shut down")
	// ErrNoUIDs means every job uid has been used.
	ErrNoUIDs = errors.New("no job uids left")
	// ErrOutputLost means some of a job's output may not have been saved: it reached the
	// size cap, or could not be read from the job or written to its file. An output
	// reader returns an error wrapping it after the last saved byte.
	ErrOutputLost = output.ErrLost
)

// Manager starts, stops, and tracks jobs. It must run as root.
//
// mu guards closing, uids, freeUIDs, and jobs. It and a job's mu are never held together,
// nor across IO, a blocking system call, or a channel operation.
type Manager struct {
	cgroups   *cgroup.Root
	killGrace time.Duration // tests change it

	// waiters counts the Starts in progress and the waiter goroutines, one per job.
	waiters sync.WaitGroup

	mu      sync.Mutex
	closing bool
	uids    int // job uids taken from the range: the next new one is uidBase+uids
	// freeUIDs holds the uids that failed Starts gave back. Start hands these out before
	// it takes a new one.
	freeUIDs []uint32
	// Jobs are never removed; there is no retention policy. See "Out of scope" in the
	// design.
	jobs map[string]*job
}

// NewManager sets up the jobs' parent cgroup at cgroupRoot (cgroup.DefaultRoot, except in
// tests) and returns a Manager; the caller must call Shutdown. It fails if the cgroup
// cannot be set up, if no disk takes an IO limit, or if job cgroups from an earlier run
// remain. Errors outside any call, such as in a job's cleanup after it ends, are logged
// with the log package.
//
// Run one Manager per host at a time: every Manager hands out the same job uids, so jobs
// of two Managers could signal each other, and two Managers on one cgroupRoot would remove
// it from under each other. Nothing enforces this; the server's fixed ports keep a second
// worker-server from starting.
func NewManager(cgroupRoot string) (*Manager, error) {
	root, skipped, err := cgroup.Setup(cgroupRoot)
	if err != nil {
		return nil, fmt.Errorf("job: %w", err)
	}
	for _, d := range skipped {
		log.Printf("job: disk %s takes no io.max; skipped", d)
	}

	return &Manager{
		cgroups:   root,
		killGrace: defaultKillGrace,
		jobs:      make(map[string]*job),
	}, nil
}

// Start runs argv as a job of owner and returns its ID. argv[0] is the absolute path of
// the binary. ctx is checked once, before setup; the job runs until it ends or is
// stopped. A failed Start leaves nothing behind.
func (m *Manager) Start(ctx context.Context, owner string, argv []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("job: start: %w", err)
	}
	if err := validate(owner, argv); err != nil {
		return "", err
	}
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()

		return "", ErrShutdown
	}
	var uid uint32
	switch {
	case len(m.freeUIDs) > 0:
		last := len(m.freeUIDs) - 1
		uid, m.freeUIDs = m.freeUIDs[last], m.freeUIDs[:last]
	case m.uids < uidCount:
		uid = uint32(uidBase + m.uids)
		m.uids++
	default:
		m.mu.Unlock()

		return "", ErrNoUIDs
	}
	m.waiters.Add(1)
	m.mu.Unlock()

	j, err := m.spawn(owner, argv, uid)
	if err != nil {
		// A failed spawn ran no job code under uid: a child that failed to exec ran only
		// Go's fork code and has been reaped. So the uid can go to another job.
		m.mu.Lock()
		m.freeUIDs = append(m.freeUIDs, uid)
		m.mu.Unlock()
		m.waiters.Done()

		return "", err
	}
	go func() {
		defer m.waiters.Done()
		j.wait(m.cgroups)
	}()

	// Shutdown may have begun during the spawn, before the job was in jobs, so it did
	// not terminate the job; do it here. Shutdown still waits for the job's waiter, which
	// counts in waiters, but cannot report a cgroup the waiter fails to empty.
	// TODO: register the job anyway, so that Shutdown reports it too.
	m.mu.Lock()
	closing := m.closing
	if !closing {
		m.jobs[j.id] = j
	}
	m.mu.Unlock()
	if closing {
		j.terminate()

		return "", ErrShutdown
	}

	return j.id, nil
}

// validate checks what Start can check before it runs anything.
func validate(owner string, argv []string) error {
	switch {
	case owner == "":
		return fmt.Errorf("job: %w: no owner", ErrInvalid)
	case len(argv) == 0:
		return fmt.Errorf("job: %w: no argv", ErrInvalid)
	case !filepath.IsAbs(argv[0]):
		return fmt.Errorf("job: %w: %q is not an absolute path", ErrInvalid, argv[0])
	}
	for _, a := range argv {
		if strings.IndexByte(a, 0) >= 0 {
			return fmt.Errorf("job: %w: argv holds a NUL byte", ErrInvalid)
		}
	}

	return nil
}

// Stop terminates the job: SIGTERM to every process in its cgroup, then, once the grace
// period ends, a kill of all that is left. It returns once the job has ended, its cgroup
// is empty, and its output has ended, or once ctx ends; ctx ends only the wait, never the
// termination. Stop on an ended job returns ErrEnded.
func (m *Manager) Stop(ctx context.Context, id string) error {
	j, err := m.lookup(id)
	if err != nil {
		return err
	}
	j.mu.Lock()
	ended := j.status.State != Running
	j.mu.Unlock()
	if ended {
		return fmt.Errorf("job %s: %w", id, ErrEnded)
	}
	// The job may end between the check above and this call. Its waiter then calls
	// terminate first, to clean up what the job left; this call does nothing, and Stop
	// still waits below for the job to end.
	j.terminate()
	select {
	case <-j.done:
		if j.cleanupErr != nil {
			return fmt.Errorf("job %s: stop: %w", id, j.cleanupErr)
		}

		return nil
	case <-ctx.Done():
		return fmt.Errorf("job %s: stop: %w", id, ctx.Err())
	}
}

// Status returns the job's status. It does not block.
func (m *Manager) Status(id string) (Status, error) {
	j, err := m.lookup(id)
	if err != nil {
		return Status{}, err
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	return j.status, nil
}

// Output returns a reader of the job's output from its first byte. Read returns the
// output, then io.EOF, or an error wrapping ErrOutputLost if some output was not saved.
// Once ctx ends, Read returns ctx.Err(). Read returns io.EOF only once the job's waiter
// has finished, when Stop would return, so Status is final by the time a reader sees the
// end. A job that closes its stdout and stderr early but keeps running holds its readers
// at the end until it exits. There is nothing to close.
func (m *Manager) Output(ctx context.Context, id string) (io.Reader, error) {
	j, err := m.lookup(id)
	if err != nil {
		return nil, err
	}

	return &outputReader{r: j.stream.NewReader(ctx), ctx: ctx, done: j.done}, nil
}

// outputReader holds back the end of a job's output until the job's waiter exits: the
// output can end before the main process does, or before the waiter records how it ended.
type outputReader struct {
	r    io.Reader
	ctx  context.Context
	done <-chan struct{} // the job's done
}

func (r *outputReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err == io.EOF {
		select {
		case <-r.done:
		case <-r.ctx.Done():
			return n, r.ctx.Err()
		}
	}

	return n, err
}

// Shutdown refuses new Starts, terminates every job, and waits until every job's cgroup
// is empty and its output has ended, or ctx ends. Then it stops watching the cgroups. Its
// error also names each job whose waiter ended without emptying the cgroup. Output stays
// readable. Calls after the first return ErrShutdown.
//
// TODO: a job stuck in uninterruptible sleep keeps its waiter, and Shutdown's helper,
// alive past Shutdown; wait on a pidfd that Shutdown can close instead of cmd.Wait.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()

		return ErrShutdown
	}
	m.closing = true
	jobs := slices.Collect(maps.Values(m.jobs))
	m.mu.Unlock()

	for _, j := range jobs {
		j.terminate()
	}
	waitersDone := make(chan struct{})
	go func() {
		m.waiters.Wait()
		close(waitersDone)
	}()
	var errs []error
	select {
	case <-waitersDone:
	case <-ctx.Done():
		errs = append(errs, fmt.Errorf("job: shutdown: %w", ctx.Err()))
	}

	// Report the cgroups that waiters could not empty, since a termination can get
	// stuck. Skip a waiter that has not finished (ctx ended first): its cleanupErr may be
	// read only once its done is closed.
	for _, j := range jobs {
		select {
		case <-j.done:
			if j.cleanupErr != nil {
				errs = append(errs, fmt.Errorf("job %s: %w", j.id, j.cleanupErr))
			}
		default:
		}
	}
	// Closing the Root makes a waiter still in cgroup.Wait return, leaving its cgroup.
	if err := m.cgroups.Close(); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}

func (m *Manager) lookup(id string) (*job, error) {
	m.mu.Lock()
	j := m.jobs[id]
	m.mu.Unlock()
	if j == nil {
		return nil, fmt.Errorf("job %q: %w", id, ErrNotFound)
	}

	return j, nil
}
