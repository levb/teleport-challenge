package output

import (
	"context"
	"io"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/levb/job-worker/testutil"
)

// BenchmarkPublish times one commit of readSize bytes; only the counters change, no bytes
// move. With no waiters, an op is just the commit. With waiters, an op first waits until
// every waiter holds the channel the commit closes, then commits, which wakes them all;
// ns/op covers that wait too. commit-ns/op times the commit alone, the writer's cost, and
// since each op waits for the woken waiters to wait again, none of them runs during a
// timed commit. commit-ns/op excludes the cost of the two clock reads, measured in the
// same run and reported as clock-ns. A waiter calls armed.Done just before it blocks, so a
// commit can land before it has blocked; commit-ns/op then reads slightly low.
func BenchmarkPublish(b *testing.B) {
	for _, waiters := range []int{0, 1, 64, 1024} {
		b.Run("waiters="+strconv.Itoa(waiters), func(b *testing.B) {
			benchPublish(b, waiters)
		})
	}
}

func benchPublish(b *testing.B, waiters int) {
	s, _ := newStreamPipe(b, math.MaxInt64)
	if waiters == 0 {
		for b.Loop() {
			s.commit(readSize, nil)
		}
		b.ReportMetric(float64(b.Elapsed())/float64(b.N), "commit-ns/op")

		return
	}
	var armed, wg sync.WaitGroup
	armed.Add(waiters)
	for range waiters {
		wg.Go(func() {
			var off int64
			for {
				n, changed, err := s.next(off)
				if err != nil {
					return
				}
				if n > 0 {
					off += n

					continue
				}
				armed.Done()
				<-changed
			}
		})
	}
	clock := clockPair()
	var commit time.Duration
	for b.Loop() {
		armed.Wait()
		armed.Add(waiters)
		start := time.Now()
		s.commit(readSize, nil)
		commit += time.Since(start)
	}
	b.ReportMetric(float64(commit)/float64(b.N)-clock, "commit-ns/op")
	b.ReportMetric(clock, "clock-ns")
	s.commit(0, io.EOF)
	wg.Wait()
}

// clockPair returns the cost in nanoseconds of the time.Now and time.Since pair that
// BenchmarkPublish puts around each commit.
func clockPair() float64 {
	const n = 100000
	var d time.Duration
	for range n {
		start := time.Now()
		d += time.Since(start)
	}

	return float64(d) / n
}

// BenchmarkPipe times moving 64 KiB through a pipe into the stream. A producer in the same
// process writes chunks of the given size, and the writer reads with the given read size.
// The discard runs are the control: the same writer with the file write removed.
// cpu-ms/GiB is the process's user and system time, so it includes the producer. Run with
// -benchtime=16384x to write exactly the 1 GiB job cap.
func BenchmarkPipe(b *testing.B) {
	for _, dst := range []string{"file", "discard"} {
		for _, write := range []int{4 << 10, 64 << 10, 1 << 20} {
			for _, read := range []int{32 << 10, 64 << 10} {
				name := dst + "/write=" + strconv.Itoa(write>>10) + "KiB/read=" + strconv.Itoa(read>>10) + "KiB"
				b.Run(name, func(b *testing.B) {
					benchPipe(b, write, read, dst == "discard")
				})
			}
		}
	}
}

func benchPipe(b *testing.B, write, read int, discard bool) {
	const op = 64 << 10
	s, w := newStreamPipe(b, math.MaxInt64)
	if discard {
		s.dst = io.Discard
	}
	chunk := make([]byte, write)
	b.SetBytes(op)
	go s.run(make([]byte, read))
	before := testutil.CPUTime(b)
	owed := 0
	for b.Loop() {
		for owed += op; owed >= write; owed -= write {
			if _, err := w.Write(chunk); err != nil {
				b.Fatalf("write pipe: %v", err)
			}
		}
	}
	if owed > 0 {
		if _, err := w.Write(chunk[:owed]); err != nil {
			b.Fatalf("write pipe: %v", err)
		}
	}
	w.Close()
	<-s.Done()
	cpu := testutil.CPUTime(b) - before
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != io.EOF {
		b.Fatalf("stream: %v", err)
	}
	gib := float64(b.N) * op / (1 << 30)
	b.ReportMetric(float64(cpu)/float64(time.Millisecond)/gib, "cpu-ms/GiB")
}

const (
	// readBenchSize is the file BenchmarkRead reads, several times the L3 cache.
	readBenchSize = 256 << 20
	// readBenchChunk is the gRPC chunk a stream reads at a time.
	readBenchChunk = 32764
	// readBenchStride spaces consecutive reads about 32 MiB apart.
	readBenchStride = 1021 * readBenchChunk
)

// BenchmarkRead times one 32764-byte Read at offsets spread across a 256 MiB file, so that
// reads come from the page cache but rarely from the CPU caches. The parallel run has
// GOMAXPROCS readers, 8 on the test box. The file is written once and shared; readers hold
// only an offset.
func BenchmarkRead(b *testing.B) {
	s, _ := newStreamPipe(b, readBenchSize)
	chunk := testutil.Pattern(1 << 20)
	for range readBenchSize / len(chunk) {
		s.save(chunk)
	}
	s.commit(0, io.EOF)
	b.Run("serial", func(b *testing.B) {
		r := s.NewReader(context.Background()).(*reader)
		buf := make([]byte, readBenchChunk)
		b.SetBytes(readBenchChunk)
		var i int64
		for b.Loop() {
			readStrided(b, r, buf, i)
			i++
		}
	})
	b.Run("parallel", func(b *testing.B) {
		var id atomic.Int64
		b.SetBytes(readBenchChunk)
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			r := s.NewReader(context.Background()).(*reader)
			buf := make([]byte, readBenchChunk)
			i := id.Add(1) * 7919
			for pb.Next() {
				readStrided(b, r, buf, i)
				i++
			}
		})
	})
}

// readStrided reads the i-th strided chunk of the read benchmark file.
func readStrided(b *testing.B, r *reader, buf []byte, i int64) {
	off := i * readBenchStride % (readBenchSize - readBenchChunk)
	r.off = off
	if n, err := r.Read(buf); n != len(buf) || err != nil {
		b.Errorf("read at %d: got %d, %v", off, n, err)
	}
}
