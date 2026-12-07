// Package output keeps a job's output in an unlinked file (deleted from its directory at
// once, so only the open descriptor keeps it) and streams it to any number of readers,
// each from the start, as it is written.
package output

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
)

// readSize is the size of the writer's pipe reads: one read can empty a pipe of the
// default size.
const readSize = 65536

// ErrLost means some output may not have been saved: the stream reached its size cap, or
// failed to write its file or to read its pipe. A reader gets an error wrapping ErrLost
// and the cause after the last saved byte.
var ErrLost = errors.New("output lost")

// Stream is the output of one job: a writer goroutine copies a pipe into an unlinked file,
// and readers read the file from the start while it grows.
//
// mu guards size, err, and changed. No other lock is taken, and no method is called,
// while it is held.
type Stream struct {
	f      *os.File
	dst    io.Writer
	pipe   *os.File
	limit  int64
	done   chan struct{}
	finish sync.Once

	mu      sync.Mutex
	size    int64
	err     error // nil while open; io.EOF once closed; wraps ErrLost once failed
	changed chan struct{}
}

// Capture creates the stream's file in dir, with mode 0600, and unlinks it at once. It
// creates a pipe and starts the writer goroutine, which copies the pipe into the file, up
// to limit bytes. It returns the pipe's write end, to use as the job's stdout and stderr.
// The caller must close it once it has tried to start the job, whether or not the start
// succeeded; otherwise the writer never sees the pipe end and never exits.
func Capture(dir string, limit int64) (*Stream, *os.File, error) {
	if limit <= 0 {
		return nil, nil, fmt.Errorf("output: cap %d: must be positive", limit)
	}
	// TODO: create it with O_TMPFILE (born unlinked), so a crash cannot leave it behind;
	// keep this path as the fallback.
	f, err := os.CreateTemp(dir, "job-output-*")
	if err != nil {
		return nil, nil, fmt.Errorf("output: create file: %w", err)
	}
	if err := os.Remove(f.Name()); err != nil {
		f.Close()

		return nil, nil, fmt.Errorf("output: unlink file: %w", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		f.Close()

		return nil, nil, fmt.Errorf("output: pipe: %w", err)
	}
	s := &Stream{f: f, dst: f, pipe: r, limit: limit, done: make(chan struct{})}
	// An idle job keeps this 64 KiB buffer (62 MiB per 1000 jobs). At scale: wait for the
	// pipe to be readable, then read into a pooled buffer.
	go s.run(make([]byte, readSize))

	return s, w, nil
}

// Finish ends the stream even if the pipe stays open, as it does when a process outside the
// job holds its write end. Call it once every process of the job has exited. All they
// wrote is in the pipe by then; the writer saves it, stops without waiting for more, and
// closes the stream. Finish returns at once; Done reports when the stream is closed.
// Calls after the first do nothing.
func (s *Stream) Finish() {
	s.finish.Do(func() {
		// The writer may have closed the pipe already. Then this fails, and the
		// writer has finished on its own.
		_ = s.pipe.SetReadDeadline(time.Now())
	})
}

// Done returns a channel that is closed when the writer has exited and the stream is closed.
func (s *Stream) Done() <-chan struct{} {
	return s.done
}

// Close releases the stream's file. Call it only after Done is closed and every reader is
// gone.
func (s *Stream) Close() error {
	if err := s.f.Close(); err != nil {
		return fmt.Errorf("output: close file: %w", err)
	}

	return nil
}

// NewReader returns a reader of the stream from its first byte. Read returns the stream's
// bytes in order, then io.EOF if the stream closed normally, or an error wrapping ErrLost
// if it failed. Once ctx is done, Read returns ctx.Err(). A Read with nothing to return
// blocks until the writer saves more or the stream ends. The reader holds only an offset,
// so there is nothing to close.
func (s *Stream) NewReader(ctx context.Context) io.Reader {
	return &reader{s: s, ctx: ctx}
}

// run copies the pipe into the stream until the pipe reaches EOF or Finish's deadline
// fires. Then it closes the pipe and the stream; if reading the pipe failed, the stream
// ends with ErrLost.
//
// If the writer shows up in profiles, splice(2) from the pipe into the file would skip the
// copy through buf. See "Performance" in the design.
//
// Runs on the stream's writer goroutine.
func (s *Stream) run(buf []byte) {
	defer close(s.done)
	var err error
	for err == nil {
		var n int
		n, err = s.pipe.Read(buf)
		s.save(buf[:n])
	}
	switch {
	case err == io.EOF:
		err = nil
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = s.drain(buf)
	}
	s.pipe.Close()
	if err == nil {
		err = io.EOF
	} else {
		err = fmt.Errorf("%w: read pipe: %w", ErrLost, err)
	}
	s.commit(0, err)
}

// drain saves what is left in the pipe without waiting for more, and stops after one pipe
// capacity. Finish runs after the job has exited, so all the job wrote is already in the
// pipe, and a pipe holds at most its capacity: the bound loses none of the job's output.
// Anything more comes from a process outside the job that still holds the write end. The
// capacity is read here, not assumed, because the job may have resized the pipe.
//
// The read deadline is cleared first: while it has expired, rc.Read fails without calling
// read. The read callback always returns true, so rc.Read never waits for the pipe to
// become readable; an empty pipe returns EAGAIN, or EOF once no writer is left, and either
// ends the drain.
//
// Runs on the stream's writer goroutine.
func (s *Stream) drain(buf []byte) error {
	if err := s.pipe.SetReadDeadline(time.Time{}); err != nil {
		return fmt.Errorf("drain: %w", err)
	}
	rc, err := s.pipe.SyscallConn()
	if err != nil {
		return fmt.Errorf("drain: %w", err)
	}
	left, err := pipeCapacity(rc)
	if err != nil {
		return fmt.Errorf("drain: pipe capacity: %w", err)
	}
	var n int
	var rerr error
	read := func(fd uintptr) bool {
		for {
			n, rerr = syscall.Read(int(fd), buf[:min(len(buf), left)])
			if rerr != syscall.EINTR {
				return true
			}
		}
	}
	for left > 0 {
		if err := rc.Read(read); err != nil {
			return fmt.Errorf("drain: %w", err)
		}
		switch {
		case rerr == syscall.EAGAIN, rerr == nil && n == 0:
			return nil
		case rerr != nil:
			return fmt.Errorf("drain: %w", rerr)
		}
		left -= n
		s.save(buf[:n])
	}

	return nil
}

// save writes p to the file and commits it, up to the cap. Once the stream has failed, it
// drops p, so that the writer keeps emptying the pipe and the job never blocks on a full
// one.
//
// Runs on the stream's writer goroutine. That is the only goroutine that changes size and
// err, so save reads them without the lock.
func (s *Stream) save(p []byte) {
	if len(p) == 0 || s.err != nil {
		return
	}
	var lost error
	if room := s.limit - s.size; int64(len(p)) > room {
		p = p[:room]
		lost = fmt.Errorf("%w: cap of %d bytes reached", ErrLost, s.limit)
	}
	var n int
	if len(p) > 0 {
		var err error
		if n, err = s.dst.Write(p); err != nil {
			lost = fmt.Errorf("%w: write file: %w", ErrLost, err)
		}
	}
	s.commit(n, lost)
}

// commit makes n more bytes visible to readers. If err is not nil and the stream has no
// final error yet, err becomes the final error. Then commit wakes every waiting reader by
// closing one channel.
//
// Runs on the stream's writer goroutine.
func (s *Stream) commit(n int, err error) {
	s.mu.Lock()
	s.size += int64(n)
	if err != nil && s.err == nil {
		s.err = err
	}
	changed := s.changed
	s.changed = nil
	s.mu.Unlock()
	if changed != nil {
		close(changed)
	}
}

// next returns how many committed bytes lie past off. When there are none, it returns the
// stream's final error if it has one, or else a channel the next commit closes.
func (s *Stream) next(off int64) (int64, <-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.size - off; n > 0 {
		return n, nil, nil
	}
	if s.err != nil {
		return 0, nil, s.err
	}
	// Allocating under the lock costs less than unlocking to allocate and locking
	// again.
	if s.changed == nil {
		s.changed = make(chan struct{})
	}

	return 0, s.changed, nil
}

type reader struct {
	s   *Stream
	ctx context.Context
	off int64
}

func (r *reader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	for {
		avail, changed, err := r.s.next(r.off)
		if err != nil {
			return 0, err
		}
		if avail > 0 {
			if avail < int64(len(p)) {
				p = p[:avail]
			}
			n, err := r.s.f.ReadAt(p, r.off)
			if err != nil {
				err = fmt.Errorf("output: read file at %d: %w", r.off, err)
			}
			r.off += int64(n)

			return n, err
		}
		select {
		case <-changed:
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
}
