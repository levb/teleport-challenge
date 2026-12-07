//go:build linux

package job

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/levb/job-worker/cgroup"
	"github.com/levb/job-worker/output"
)

// spawn creates the job's cgroup and output stream and starts its main process in them.
// On error it leaves nothing behind.
func (m *Manager) spawn(owner string, argv []string, uid uint32) (*job, error) {
	id := rand.Text()
	g, err := m.cgroups.Create(id)
	if err != nil {
		return nil, fmt.Errorf("job: %w", err)
	}
	stream, w, err := output.Capture(outputDir, outputCap)
	if err != nil {
		if rerr := m.cgroups.Remove(g); rerr != nil {
			log.Printf("job %s: remove cgroup after a failed start: %v", id, rerr)
		}

		return nil, fmt.Errorf("job: %w", err)
	}
	cmd := &exec.Cmd{
		Path: argv[0],
		Args: argv,
		Env:  []string{}, // not nil, which would pass on the server's environment
		Dir:  "/",
		// A nil Stdin reads /dev/null. The child gets an *os.File as is; any other
		// writer would make exec copy through a pipe of its own, and cmd.Wait would then
		// wait for every descendant to close it.
		Stdout: w,
		Stderr: w,
		SysProcAttr: &syscall.SysProcAttr{
			Setsid:      true,
			UseCgroupFD: true,
			CgroupFD:    g.FD(),
			Credential:  &syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}},
		},
	}
	err = cmd.Start()
	w.Close()
	if err != nil {
		// No process of the job is left: a child that failed to exec has been reaped.
		stream.Finish()
		<-stream.Done()
		if cerr := stream.Close(); cerr != nil {
			log.Printf("job %s: close output after a failed start: %v", id, cerr)
		}
		// On some kernels a process that was just reaped still counts in its cgroup for
		// a moment, and the rmdir fails with EBUSY. So wait for the cgroup to report
		// itself empty first, as the waiter does. One that never held a process reports
		// that at once.
		if werr := g.Wait(context.Background()); werr != nil {
			log.Printf("job %s: wait for the cgroup to empty after a failed start: %v", id, werr)
		}
		if rerr := m.cgroups.Remove(g); rerr != nil {
			log.Printf("job %s: remove cgroup after a failed start: %v", id, rerr)
		}
		if rejected(err) {
			return nil, fmt.Errorf("job: %w: %w", ErrInvalid, err)
		}

		return nil, fmt.Errorf("job: %w", err)
	}

	return &job{
		id:        id,
		cmd:       cmd,
		cgroup:    g,
		stream:    stream,
		killGrace: m.killGrace,
		done:      make(chan struct{}),
		status:    Status{Owner: owner, State: Running, Started: time.Now()},
	}, nil
}

// rejected reports whether err, from starting a process, is execve refusing the binary
// or argv: missing, not executable by the job's uid, open for writing, of a format the
// kernel cannot run (the binary or its ELF interpreter), or too long. Two errnos that a
// client can cause are left out on purpose, since they can be the server's fault too.
// EINVAL: execve returns it for a malformed binary, but so do the clone and the
// credential steps of the same call. EIO: execve returns it for an ELF interpreter
// shorter than an ELF header, but so does a failing disk.
func rejected(err error) bool {
	var errno syscall.Errno

	return errors.As(err, &errno) && slices.Contains([]syscall.Errno{
		syscall.ENOENT, syscall.ENOTDIR, syscall.ELOOP, syscall.ENAMETOOLONG,
		syscall.EACCES, syscall.ENOEXEC, syscall.E2BIG,
		syscall.ETXTBSY, syscall.EISDIR, syscall.ELIBBAD,
	}, errno)
}

// job is one job. The fields up to done are set at creation and never change.
type job struct {
	id        string
	cmd       *exec.Cmd
	cgroup    *cgroup.Group
	stream    *output.Stream
	killGrace time.Duration

	// done is closed when the waiter exits: the state is fixed and, unless cleanupErr
	// says why not, the cgroup is empty and the output has ended.
	done       chan struct{}
	cleanupErr error // written only before done is closed, read only after

	mu        sync.Mutex // guards the fields below
	status    Status
	killTimer *time.Timer // armed by the first terminate, so nil until the job is terminated
	killed    bool        // the kill timer has fired
}

// wait runs on the job's waiter goroutine. When the main process exits, it fixes the
// job's state and terminates whatever is left in the cgroup. Once the cgroup is empty,
// it ends the output stream and removes the cgroup.
func (j *job) wait(cgroups *cgroup.Root) {
	defer close(j.done)
	werr := j.cmd.Wait()
	j.captureStatus(werr)

	j.terminate()
	// Only Shutdown, by closing cgroups, or an inotify read error, which stops their
	// event dispatcher, ends this wait early.
	if err := j.cgroup.Wait(context.Background()); err != nil {
		// The cgroup may still hold processes, which may still write, so the output
		// stays open and the cgroup stays; the next server start refuses to run and
		// names it. Besides those two, Wait fails only if a read of cgroup.events fails
		// (EMFILE, ENOMEM) or if its Kill of the frozen cgroup fails. Either way no
		// further event may come, so only a timer could retry; the kill timer, if it
		// has not fired yet, makes one more Kill.
		// TODO: retry the wait and the kill on a timer, with backoff, until the cgroup
		// is empty.
		j.cleanupErr = fmt.Errorf("cgroup not emptied: %w", err)
		log.Printf("job %s: cgroup not emptied, leaving it and the output open: %v", j.id, err)

		return
	}
	j.mu.Lock()
	j.killTimer.Stop()
	j.mu.Unlock()
	j.stream.Finish()
	<-j.stream.Done()
	// The output file stays open until the server exits, since closing it deletes the
	// output; there is no retention policy. See "Out of scope" in the design.
	if err := cgroups.Remove(j.cgroup); err != nil {
		// The job has stopped; only its empty cgroup directory is left, which the next
		// server start refuses and names.
		log.Printf("job %s: remove cgroup: %v", j.id, err)
	}
}

// captureStatus fixes the job's status once its main process has ended; werr is what
// cmd.Wait returned. The state comes from how the process ended and from whether, by
// then, the job was being terminated (the kill timer is armed) or killed (it fired).
func (j *job) captureStatus(werr error) {
	ps := j.cmd.ProcessState // nil if the wait failed
	sig := 0
	if ps == nil {
		log.Printf("job %s: wait for main process, exit status unknown: %v", j.id, werr)
	} else if ws := ps.Sys().(syscall.WaitStatus); ws.Signaled() {
		sig = int(ws.Signal())
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	state := Exited
	switch {
	case j.killed && sig == int(syscall.SIGKILL):
		state = Killed
	case j.killTimer != nil:
		state = Stopped
	case sig != 0:
		state = Signaled
	}
	j.status.State, j.status.ExitCode, j.status.Signal = state, ps.ExitCode(), sig
	j.status.Ended = time.Now()
}

// terminate, the first time it is called, sends SIGTERM to every process in the job's
// cgroup and arms the kill timer.
func (j *job) terminate() {
	j.mu.Lock()
	if j.killTimer != nil {
		j.mu.Unlock()

		return
	}
	// Armed before the signal, so that once the waiter sees the cgroup empty there is a
	// timer to stop.
	j.killTimer = time.AfterFunc(j.killGrace, j.kill)
	j.mu.Unlock()
	if err := j.cgroup.Signal(syscall.SIGTERM); err != nil {
		log.Printf("job %s: send SIGTERM: %v", j.id, err)
	}
}

// kill runs when the grace period ends, and kills everything left in the cgroup.
func (j *job) kill() {
	j.mu.Lock()
	j.killed = true
	j.mu.Unlock()
	if err := j.cgroup.Kill(); err != nil {
		log.Printf("job %s: kill: %v", j.id, err)
	}
}
