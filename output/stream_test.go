package output

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/levb/job-worker/testutil"
)

// hangGuard bounds every wait in these tests, so that a hang fails the test with a message.
// No test relies on it for timing.
const hangGuard = 20 * time.Second

// guardCtx returns a context that ends at the hang guard, so a reader that is never woken
// fails with a message instead of at the package timeout.
func guardCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	t.Cleanup(cancel)

	return ctx
}

// newStreamPipe builds a stream as Capture does, but does not start its writer, so that a
// test can replace dst or pick the read size first. It returns the stream and its pipe's
// write end; the file and both ends of the pipe are closed at cleanup.
func newStreamPipe(tb testing.TB, limit int64) (*Stream, *os.File) {
	tb.Helper()
	f, err := os.CreateTemp(tb.TempDir(), "output")
	if err != nil {
		tb.Fatalf("create: %v", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		f.Close()
		tb.Fatalf("pipe: %v", err)
	}
	tb.Cleanup(func() {
		w.Close()
		r.Close()
		f.Close()
	})

	return &Stream{f: f, dst: f, pipe: r, limit: limit, done: make(chan struct{})}, w
}

// newTestStream is newStreamPipe with a goroutine leak check.
func newTestStream(t *testing.T, limit int64) (*Stream, *os.File) {
	t.Helper()
	testutil.CheckNoLeaks(t)

	return newStreamPipe(t, limit)
}

// startTestStream starts s's writer with bufSize reads; at cleanup it closes w and waits for
// the writer to exit.
func startTestStream(t *testing.T, s *Stream, w *os.File, bufSize int) {
	t.Helper()
	go s.run(make([]byte, bufSize))
	t.Cleanup(func() {
		w.Close()
		waitDone(t, s)
	})
}

func waitDone(t *testing.T, s *Stream) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(hangGuard):
		t.Fatalf("writer did not exit")
	}
}

// waitParked returns once a reader of s is waiting for a commit.
func waitParked(t *testing.T, s *Stream) {
	t.Helper()
	testutil.WaitFor(t, "a reader parked", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		return s.changed != nil
	})
}

func writePipe(t *testing.T, w *os.File, p []byte) {
	t.Helper()
	if err := w.SetWriteDeadline(time.Now().Add(hangGuard)); err != nil {
		t.Fatalf("set write deadline: %v", err)
	}
	if _, err := w.Write(p); err != nil {
		t.Fatalf("write pipe: %v", err)
	}
}

// capacity returns what the drain will take as the capacity of s's pipe.
func capacity(t *testing.T, s *Stream) int {
	t.Helper()
	rc, err := s.pipe.SyscallConn()
	if err != nil {
		t.Fatalf("syscall conn: %v", err)
	}
	n, err := pipeCapacity(rc)
	if err != nil {
		t.Fatalf("pipe capacity: %v", err)
	}

	return n
}

// readAll reads r to its end with bufSize reads, returning nil at io.EOF.
func readAll(r io.Reader, bufSize int) ([]byte, error) {
	var out []byte
	buf := make([]byte, bufSize)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

// checkRead reads all of s from the start and fails unless it is want, then EOF.
func checkRead(t *testing.T, s *Stream, want []byte) {
	t.Helper()
	got, err := readAll(s.NewReader(guardCtx(t)), 4096)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read: got %d bytes, %v; want %d identical, EOF", len(got), err, len(want))
	}
}

// failWriter passes up to n bytes to w, then fails with err. With heal set, it fails once
// and then passes writes on again, as a disk that frees space would.
type failWriter struct {
	w      io.Writer
	n      int
	err    error
	heal   bool
	failed bool
}

func (f *failWriter) Write(p []byte) (int, error) {
	if f.failed && f.heal {
		return f.w.Write(p)
	}
	n, err := f.w.Write(p[:min(len(p), f.n)])
	f.n -= n
	if err == nil && n < len(p) {
		f.failed = true
		err = f.err
	}

	return n, err
}

// stallWriter passes writes to w and counts them. Its first Write, after passing the bytes
// on, closes entered and blocks until release is closed.
type stallWriter struct {
	w       io.Writer
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	writes  int
}

func newStallWriter(w io.Writer) *stallWriter {
	return &stallWriter{w: w, entered: make(chan struct{}), release: make(chan struct{})}
}

func (s *stallWriter) Write(p []byte) (int, error) {
	s.writes++
	n, err := s.w.Write(p)
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})

	return n, err
}

func TestCapture(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
		limit   int64
		wantErr bool
	}{
		{name: "ok", limit: 1},
		{name: "missing dir", missing: true, limit: 1, wantErr: true},
		{name: "zero cap", limit: 0, wantErr: true},
		{name: "negative cap", limit: -1, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testutil.CheckNoLeaks(t)
			dir := t.TempDir()
			if tc.missing {
				dir = filepath.Join(dir, "missing")
			}
			s, w, err := Capture(dir, tc.limit)
			if tc.wantErr {
				if err == nil {
					w.Close()
					waitDone(t, s)
					s.Close()
					t.Fatalf("Capture: got nil error")
				}

				return
			}
			if err != nil {
				t.Fatalf("Capture: %v", err)
			}
			defer s.Close()
			fi, err := s.f.Stat()
			if err != nil {
				t.Fatalf("stat: %v", err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("mode: got %v, want 0600", perm)
			}
			if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 0 {
				t.Errorf("file still linked: %+v", fi.Sys())
			}
			if ents, err := os.ReadDir(dir); err != nil || len(ents) != 0 {
				t.Errorf("dir: got %v, %v; want empty", ents, err)
			}
			w.Close()
			waitDone(t, s)
		})
	}
}

func TestReaders(t *testing.T) {
	const size = 256 << 10
	for _, tc := range []struct {
		name                string
		early, middle, late int
	}{
		{name: "many readers", early: 64},
		{name: "late joiners mid-stream", early: 4, middle: 16},
		{name: "late joiners after end", late: 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, w := newTestStream(t, size)
			startTestStream(t, s, w, readSize)
			ctx := guardCtx(t)
			data := testutil.Pattern(size)
			total := tc.early + tc.middle + tc.late
			got := make([][]byte, total)
			errs := make([]error, total)
			var wg sync.WaitGroup
			next := 0
			startReaders := func(k int) {
				for range k {
					i := next
					wg.Go(func() { got[i], errs[i] = readAll(s.NewReader(ctx), 32768) })
					next++
				}
			}
			startReaders(tc.early)
			writePipe(t, w, data[:size/2])
			startReaders(tc.middle)
			writePipe(t, w, data[size/2:])
			w.Close()
			waitDone(t, s)
			startReaders(tc.late)
			wg.Wait()
			for i := range total {
				if errs[i] != nil {
					t.Errorf("reader %d: %v", i, errs[i])
				}
				if !bytes.Equal(got[i], data) {
					t.Errorf("reader %d: got %d bytes, want %d identical", i, len(got[i]), len(data))
				}
			}
		})
	}
}

func TestBinaryRoundTrip(t *testing.T) {
	data := testutil.Pattern(3*32768 + 257)
	for _, bufSize := range []int{1, 65537} {
		t.Run("buf="+strconv.Itoa(bufSize), func(t *testing.T) {
			s, w := newTestStream(t, int64(len(data)))
			startTestStream(t, s, w, readSize)
			ctx := guardCtx(t)
			done := make(chan struct{})
			var got []byte
			var err error
			go func() {
				defer close(done)
				got, err = readAll(s.NewReader(ctx), bufSize)
			}()
			for p := data; len(p) > 0; {
				n := min(len(p), 1000)
				writePipe(t, w, p[:n])
				p = p[n:]
			}
			w.Close()
			<-done
			if err != nil {
				t.Fatalf("read with %d-byte buffer: %v", bufSize, err)
			}
			if !bytes.Equal(got, data) {
				t.Fatalf("read with %d-byte buffer: got %d bytes, want %d identical", bufSize, len(got), len(data))
			}
		})
	}
}

func TestLost(t *testing.T) {
	errDisk := errors.New("disk full")
	for _, tc := range []struct {
		name      string
		limit     int64
		input     int
		split     int
		diskFull  bool
		failAfter int
		heal      bool
		want      int
		wantErr   error
	}{
		{name: "under cap", limit: 1000, input: 999, want: 999},
		{name: "at cap", limit: 1000, input: 1000, want: 1000},
		{name: "one past cap", limit: 1000, input: 1001, want: 1000, wantErr: ErrLost},
		{name: "past cap after reaching it", limit: 1000, input: 1001, split: 1000, want: 1000, wantErr: ErrLost},
		{name: "far past cap keeps draining", limit: 1000, input: 4 << 20, want: 1000, wantErr: ErrLost},
		{name: "write error", limit: 1 << 30, input: 1 << 20, diskFull: true, failAfter: 50000, want: 50000, wantErr: errDisk},
		{name: "write error, then the disk recovers", limit: 1 << 30, input: 1 << 20, diskFull: true, failAfter: 50000, heal: true, want: 50000, wantErr: errDisk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, w := newTestStream(t, tc.limit)
			if tc.diskFull {
				s.dst = &failWriter{w: s.f, n: tc.failAfter, err: errDisk, heal: tc.heal}
			}
			startTestStream(t, s, w, readSize)
			ctx := guardCtx(t)
			data := testutil.Pattern(tc.input)
			done := make(chan struct{})
			var early []byte
			var earlyErr error
			go func() {
				defer close(done)
				early, earlyErr = readAll(s.NewReader(ctx), 4096)
			}()
			if tc.split > 0 {
				writePipe(t, w, data[:tc.split])
				if _, err := io.ReadFull(s.NewReader(ctx), make([]byte, tc.split)); err != nil {
					t.Fatalf("read first part: %v", err)
				}
			}
			writePipe(t, w, data[tc.split:])
			w.Close()
			waitDone(t, s)
			<-done
			if fi, err := s.f.Stat(); err != nil {
				t.Errorf("stat: %v", err)
			} else if fi.Size() != int64(tc.want) {
				t.Errorf("file: got %d bytes, want %d", fi.Size(), tc.want)
			}
			late, lateErr := readAll(s.NewReader(ctx), 4096)
			for _, r := range []struct {
				name string
				got  []byte
				err  error
			}{{"early reader", early, earlyErr}, {"late reader", late, lateErr}} {
				if !bytes.Equal(r.got, data[:tc.want]) {
					t.Errorf("%s: got %d bytes, want %d identical", r.name, len(r.got), tc.want)
				}
				switch {
				case tc.wantErr == nil && r.err != nil:
					t.Errorf("%s: got %v, want EOF", r.name, r.err)
				case tc.wantErr != nil && (!errors.Is(r.err, tc.wantErr) || !errors.Is(r.err, ErrLost)):
					t.Errorf("%s: got %v, want %v wrapping %v", r.name, r.err, ErrLost, tc.wantErr)
				}
			}
		})
	}
}

// TestPipeReadError closes the pipe's read end before the writer starts, so its first Read
// fails: readers get what was saved, then the failure.
func TestPipeReadError(t *testing.T) {
	s, w := newTestStream(t, 1<<20)
	data := testutil.Pattern(5000)
	s.save(data)
	s.pipe.Close()
	startTestStream(t, s, w, readSize)
	waitDone(t, s)
	got, err := readAll(s.NewReader(guardCtx(t)), 4096)
	if !bytes.Equal(got, data) {
		t.Errorf("got %d bytes, want %d identical", len(got), len(data))
	}
	if !errors.Is(err, ErrLost) || !errors.Is(err, os.ErrClosed) {
		t.Errorf("got %v, want %v wrapping %v", err, ErrLost, os.ErrClosed)
	}
}

func TestContextCancel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    bool
		parked  bool
		timeout time.Duration
		want    error
	}{
		{name: "canceled before read", want: context.Canceled},
		{name: "canceled with data available", data: true, want: context.Canceled},
		{name: "canceled while waiting", parked: true, want: context.Canceled},
		{name: "deadline exceeded", timeout: time.Millisecond, want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, w := newTestStream(t, 1<<20)
			startTestStream(t, s, w, readSize)
			guard := guardCtx(t)
			data := testutil.Pattern(1000)
			if tc.data {
				writePipe(t, w, data)
				if _, err := io.ReadFull(s.NewReader(guard), make([]byte, len(data))); err != nil {
					t.Fatalf("read committed data: %v", err)
				}
			}
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.timeout > 0 {
				ctx, cancel = context.WithTimeout(guard, tc.timeout)
			} else {
				ctx, cancel = context.WithCancel(guard)
			}
			defer cancel()
			if !tc.parked && tc.timeout == 0 {
				cancel()
			}
			readDone := make(chan error, 1)
			go func() {
				_, err := s.NewReader(ctx).Read(make([]byte, 100))
				readDone <- err
			}()
			if tc.parked {
				waitParked(t, s)
				cancel()
			}
			select {
			case err := <-readDone:
				if err != tc.want {
					t.Fatalf("read: got %v, want %v", err, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still blocked 5s after cancel")
			}
			writePipe(t, w, data[len(data)/2:])
			w.Close()
			want := data[len(data)/2:]
			if tc.data {
				want = append(slices.Clip(data), want...)
			}
			checkRead(t, s, want)
		})
	}
}

// TestNoBytesPastCommit holds the writer after its file write and before the commit: the
// bytes are in the file, and a reader must still wait for them.
func TestNoBytesPastCommit(t *testing.T) {
	s, w := newTestStream(t, 1<<20)
	stall := newStallWriter(s.f)
	s.dst = stall
	startTestStream(t, s, w, readSize)
	data := testutil.Pattern(1000)
	writePipe(t, w, data)
	<-stall.entered
	if fi, err := s.f.Stat(); err != nil || fi.Size() != int64(len(data)) {
		t.Fatalf("file: got %v, %v; want %d bytes written", fi, err, len(data))
	}
	ctx, cancel := context.WithCancel(guardCtx(t))
	defer cancel()
	readDone := make(chan error, 1)
	go func() {
		n, err := s.NewReader(ctx).Read(make([]byte, 100))
		if n != 0 {
			err = errors.New("read uncommitted bytes")
		}
		readDone <- err
	}()
	waitParked(t, s)
	cancel()
	if err := <-readDone; err != context.Canceled {
		t.Fatalf("read: got %v, want %v", err, context.Canceled)
	}
	close(stall.release)
	w.Close()
	checkRead(t, s, data)
}

// TestNoLostWakeups saves one byte at a time and waits until every reader has read it
// before saving the next, so that commits often land while a reader is between checking
// for data and waiting. If a commit could slip in between, that reader would sleep through
// it and the test would hang until the hang guard. The bug it guards against, unlocking
// between the check and taking changed, makes it fail reliably only under -race, which
// widens the window.
func TestNoLostWakeups(t *testing.T) {
	const (
		readers = 8
		rounds  = 2000
	)
	s, _ := newTestStream(t, rounds)
	ctx := guardCtx(t)
	data := testutil.Pattern(rounds)
	acks := make(chan struct{}, readers)
	errs := make(chan error, readers)
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			r := s.NewReader(ctx)
			buf := make([]byte, 1)
			for i := 0; ; i++ {
				n, err := r.Read(buf)
				if err == io.EOF && i == rounds {
					errs <- nil

					return
				}
				if err != nil {
					errs <- err

					return
				}
				if n != 1 || buf[0] != data[i] {
					errs <- errors.New("wrong byte")

					return
				}
				acks <- struct{}{}
			}
		})
	}
	for i := range rounds {
		s.save(data[i : i+1])
		for range readers {
			select {
			case <-acks:
			case <-ctx.Done():
				s.commit(0, io.EOF)
				wg.Wait()
				t.Fatalf("round %d: readers stuck", i)
			}
		}
	}
	s.commit(0, io.EOF)
	wg.Wait()
	for range readers {
		if err := <-errs; err != nil {
			t.Errorf("reader: %v", err)
		}
	}
}

// TestDrain holds the writer in a file write while more output reaches the pipe and
// Finish's deadline expires. The drain must still save that output, whether the write end
// is still open or already closed. With a full pipe and small reads, the drain takes
// several reads and stops at one pipe capacity without losing a byte.
func TestDrain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		closed bool
		full   bool
	}{
		{name: "pipe held open"},
		{name: "pipe closed", closed: true},
		{name: "pipe full", full: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bufSize, size := readSize, 9000
			s, w := newTestStream(t, 1<<30)
			if tc.full {
				bufSize, size = 4096, 100+capacity(t, s)
			}
			stall := newStallWriter(s.f)
			s.dst = stall
			startTestStream(t, s, w, bufSize)
			data := testutil.Pattern(size)
			writePipe(t, w, data[:100])
			<-stall.entered
			writePipe(t, w, data[100:])
			if tc.closed {
				w.Close()
			}
			s.Finish()
			close(stall.release)
			waitDone(t, s)
			checkRead(t, s, data)
			if want := 1 + (size-100+bufSize-1)/bufSize; tc.full && stall.writes != want {
				t.Fatalf("file writes: got %d, want %d", stall.writes, want)
			}
		})
	}
}

// TestDrainBound feeds every saved byte back into the pipe, as a process outside the job
// that holds the write end and never stops writing would, so the pipe never empties. The
// drain must stop after one pipe capacity and close the stream with EOF.
func TestDrainBound(t *testing.T) {
	s, w := newTestStream(t, 4<<20)
	pipeCap := capacity(t, s)
	stall := newStallWriter(io.MultiWriter(s.f, w))
	s.dst = stall
	startTestStream(t, s, w, readSize)
	data := testutil.Pattern(1000)
	writePipe(t, w, data)
	<-stall.entered
	s.Finish()
	close(stall.release)
	waitDone(t, s)
	got, err := readAll(s.NewReader(guardCtx(t)), 4096)
	if err != nil {
		t.Fatalf("read: got %v, want EOF", err)
	}
	if most := len(data) + pipeCap; len(got) < len(data) || len(got) > most {
		t.Fatalf("got %d bytes, want %d to %d", len(got), len(data), most)
	}
	for i := 0; i < len(got); i += len(data) {
		if p := got[i:min(i+len(data), len(got))]; !bytes.Equal(p, data[:len(p)]) {
			t.Fatalf("bytes at %d differ from what was fed back", i)
		}
	}
}

// TestFinishRacesPipeClose closes the write end and calls Finish at the same time, so that
// Finish's deadline races the writer's own close of the pipe. Iterations alternate which of
// the two runs on a new goroutine.
func TestFinishRacesPipeClose(t *testing.T) {
	testutil.CheckNoLeaks(t)
	ctx := guardCtx(t)
	dir := t.TempDir()
	data := testutil.Pattern(1000)
	for i := range 200 {
		s, w, err := Capture(dir, 1<<20)
		if err != nil {
			t.Fatalf("Capture: %v", err)
		}
		writePipe(t, w, data)
		spawned, inline := func() { w.Close() }, s.Finish
		if i%2 == 1 {
			spawned, inline = inline, spawned
		}
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			spawned()
		}()
		inline()
		<-ran
		waitDone(t, s)
		got, err := readAll(s.NewReader(ctx), 4096)
		s.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("iteration %d: got %d bytes, %v; want %d identical", i, len(got), err, len(data))
		}
	}
}

// TestFinish calls Finish while the writer waits in a read of a pipe that stays open: it
// must wake the writer, which closes the stream.
func TestFinish(t *testing.T) {
	s, w := newTestStream(t, 1<<20)
	startTestStream(t, s, w, readSize)
	data := testutil.Pattern(5000)
	r := s.NewReader(guardCtx(t))
	writePipe(t, w, data)
	if _, err := io.ReadFull(r, make([]byte, len(data))); err != nil {
		t.Fatalf("read: %v", err)
	}
	s.Finish()
	waitDone(t, s)
	if n, err := r.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Fatalf("read after finish: got %d, %v; want 0, EOF", n, err)
	}
}
