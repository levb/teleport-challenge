//go:build linux

package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	jobworkerv1pb "github.com/levb/job-worker/api/v1"
	"github.com/levb/job-worker/job"
	"github.com/levb/job-worker/testutil"
)

// benchOutput is the size of the output that BenchmarkStream streams.
const benchOutput = 256 << 20

// BenchmarkStream times streaming one ended job's output, 256 MiB from the page cache,
// over loopback to 1 and 8 concurrent clients, each with a connection of its own, as each
// worker CLI would. The paths:
//
//   - grpc: the real server at 32764-byte chunks (ours), 32768 (4 bytes past grpc-go's
//     32 KiB buffer tier), and 1 MiB-4 (the top of its 1 MiB tier).
//   - http: the real server at 256 KiB writes (ours), 64 KiB, and 32 KiB. It opens a
//     connection per stream, so its handshake is in the numbers.
//   - tls and tcp, the controls: the output in 256 KiB writes on a bare mTLS (same
//     config) or TCP connection, one per stream, with no HTTP or authorization.
//
// Every client reads into a 256 KiB buffer, as the CLI does for HTTP. Clients and server
// share the process, so B/op, allocs/op, and cpu-ms/GiB (user and system time from
// getrusage) count both ends. MB/s is the aggregate. The numbers in "Streaming" in
// docs/performance.md were measured with -cpu 2 and -cpu 8.
func BenchmarkStream(b *testing.B) {
	m := testManager(b)
	p := newPKI(b)
	cfg := p.user(b, "alice", "user")
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	id, err := m.Start(ctx, "alice", []string{"/usr/bin/head", "-c", fmt.Sprint(benchOutput), "/dev/zero"})
	if err != nil {
		b.Fatal(err)
	}
	// One read to the end waits for the job's output to end, and fills the page cache.
	out, err := m.Output(ctx, id)
	if err != nil {
		b.Fatal(err)
	}
	if n, err := io.Copy(io.Discard, out); err != nil || n != benchOutput {
		b.Fatalf("first read: %d bytes, %v; want %d", n, err, benchOutput)
	}

	paths := []struct {
		name  string
		chunk int
	}{
		{"grpc", grpcChunk},
		{"grpc", 32768},
		{"grpc", 1<<20 - 4},
		{"http", httpChunk},
		{"http", 64 << 10},
		{"http", 32 << 10},
		{"tls", httpChunk},
		{"tcp", httpChunk},
	}
	for _, path := range paths {
		for _, streams := range []int{1, 8} {
			b.Run(fmt.Sprintf("%s/chunk=%d/streams=%d", path.name, path.chunk, streams), func(b *testing.B) {
				read := streamReader(b, m, p, cfg, id, path.name, path.chunk, streams)
				b.SetBytes(int64(benchOutput * streams))
				b.ReportAllocs()
				before := testutil.CPUTime(b)
				for b.Loop() {
					var wg sync.WaitGroup
					for i := range streams {
						wg.Go(func() {
							if n, err := read(i); err != nil || n != benchOutput {
								b.Errorf("read %d of %d bytes: %v", n, benchOutput, err)
							}
						})
					}
					wg.Wait()
				}
				cpu := testutil.CPUTime(b) - before
				gib := float64(b.N) * benchOutput * float64(streams) / (1 << 30)
				b.ReportMetric(float64(cpu)/float64(time.Millisecond)/gib, "cpu-ms/GiB")
			})
		}
	}
}

// streamReader serves the output of job id on path, in chunks or writes of chunk bytes,
// and returns a function that reads all of it as client i, for i below streams.
func streamReader(b *testing.B, m *job.Manager, p *testPKI, cfg *tls.Config, id, path string, chunk, streams int) func(i int) (int64, error) {
	bufs := make([][]byte, streams)
	for i := range bufs {
		bufs[i] = make([]byte, httpChunk)
	}
	switch path {
	case "tls", "tcp":
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			b.Fatal(err)
		}
		var clientCfg *tls.Config
		if path == "tls" {
			ln, clientCfg = tls.NewListener(ln, p.server), cfg
		}
		serveRaw(b, ln, m, id, chunk)
		addr := fmt.Sprintf("localhost:%d", ln.Addr().(*net.TCPAddr).Port)

		return func(i int) (int64, error) { return readRaw(addr, clientCfg, bufs[i]) }
	}
	s := New(m, p.server)
	if path == "grpc" {
		s.h.grpcChunk = chunk
	} else {
		s.h.httpChunk = chunk
	}
	grpcAddr, httpAddr := serve(b, s)
	clients := make([]testClient, streams)
	for i := range clients {
		clients[i] = newClient(b, cfg, grpcAddr, httpAddr)
	}
	if path == "http" {
		return func(i int) (int64, error) { return readHTTP(clients[i], id, bufs[i]) }
	}

	return func(i int) (int64, error) {
		n, largest, err := readGRPC(clients[i], id)
		if err == nil && largest != chunk {
			err = fmt.Errorf("largest chunk %d bytes; want %d", largest, chunk)
		}

		return n, err
	}
}

// readGRPC streams the job's output and returns how many bytes it got, and the size of
// the largest chunk.
func readGRPC(c testClient, id string) (n int64, largest int, err error) {
	stream, err := c.grpc.StreamOutput(context.Background(), &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		return 0, 0, err
	}
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			return n, largest, nil
		}
		if err != nil {
			return n, largest, err
		}
		n += int64(len(chunk.GetData()))
		largest = max(largest, len(chunk.GetData()))
	}
}

// readHTTP reads the job's output over HTTP into buf, over and over, as the CLI would
// read it to write stdout, and returns how many bytes it got.
func readHTTP(c testClient, id string, buf []byte) (int64, error) {
	resp, err := c.output(context.Background(), http.MethodGet, id)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	n, err := readAll(resp.Body, buf)
	if err != nil {
		return n, err
	}
	if got := resp.Trailer.Get("Job-Output"); got != "eof" {
		return n, fmt.Errorf("Job-Output trailer %q; want eof", got)
	}

	return n, nil
}

// serveRaw writes the output of job id, chunk bytes at a time, to each connection that ln
// accepts, then closes it. At cleanup it closes ln and waits for its goroutines.
func serveRaw(b *testing.B, ln net.Listener, m *job.Manager, id string, chunk int) {
	var wg sync.WaitGroup
	b.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer conn.Close()
				if err := writeOutput(conn, m, id, make([]byte, chunk)); err != nil {
					b.Error(err)
				}
			})
		}
	})
}

// writeOutput writes the output of job id to w, through buf.
func writeOutput(w io.Writer, m *job.Manager, id string, buf []byte) error {
	out, err := m.Output(context.Background(), id)
	if err != nil {
		return err
	}
	for {
		n, err := out.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// readRaw connects to addr, over mTLS if cfg is not nil, reads into buf until the server
// closes the connection, and returns how many bytes it got.
func readRaw(addr string, cfg *tls.Config, buf []byte) (int64, error) {
	d := &net.Dialer{Timeout: hangGuard}
	var conn net.Conn
	var err error
	if cfg != nil {
		conn, err = tls.DialWithDialer(d, "tcp", addr, cfg)
	} else {
		conn, err = d.Dial("tcp", addr)
	}
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	return readAll(conn, buf)
}

// readAll reads r into buf, over and over, until io.EOF, and returns how many bytes it
// got.
func readAll(r io.Reader, buf []byte) (int64, error) {
	var n int64
	for {
		k, err := r.Read(buf)
		n += int64(k)
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}
