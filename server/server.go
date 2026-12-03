//go:build linux

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	jobworkerv1pb "github.com/levb/job-worker/api/v1"
	"github.com/levb/job-worker/job"
)

// TODO: Add configuration system.
const (
	// grpcChunk is the most output per OutputChunk message. With the field's 1-byte tag
	// and 3-byte length, a full chunk encodes to exactly 32768 bytes, the largest size
	// grpc-go serves from its 32 KiB buffer pool. 4 bytes more and it would take a buffer
	// from the 1 MiB pool. grpc-go zeroes a pooled buffer's whole capacity on every use, so
	// that is 32 times the zeroing: BenchmarkStream at 32768 gets 58% of the throughput
	// for 1 stream and 39% for 8, at 1.8x and 2.6x the CPU. 1 MiB-4 chunks are 22% faster
	// for 1 stream but would hold about 16x the memory per stalled stream (expected, not
	// measured). See "Streaming" in docs/performance.md.
	grpcChunk          = 32764
	grpcStreamsPerConn = 128
	keepaliveTime      = 60 * time.Second // idle time before the server pings a client
	keepaliveTimeout   = 20 * time.Second // wait for the ping's ack, then close

	// httpChunk is the size of each write of the HTTP body. In BenchmarkStream, 64 KiB
	// writes cost 20% more CPU per byte for 1 stream and 8% for 8, and 32 KiB writes 41%
	// and 10% (see "Streaming" in docs/performance.md).
	httpChunk = 256 << 10
	// TODO: one user can take all 256 streams; add a cap per user. See "Out of scope" in
	// the design.
	maxHTTPStreams = 256
	// httpWriteTimeout bounds each write of a body, so that a client that stops reading
	// is dropped.
	httpWriteTimeout = 60 * time.Second

	// handshakeTimeout bounds a new connection's TLS handshake on both ports, and on the
	// HTTP port the reading of the request headers too, so that a peer that has not
	// authenticated holds a connection only briefly.
	handshakeTimeout = 10 * time.Second

	// stopTimeout bounds how long Stop waits for its job to end, whatever the client's
	// deadline. It is above the kill grace and the CLI's 15s.
	stopTimeout = 30 * time.Second
)

// Server serves a job.Manager's jobs over gRPC, and their output over HTTP/1.1 at
// GET /v1/jobs/{id}/output.
type Server struct {
	h    *handler
	grpc *grpc.Server
	http *http.Server
}

// handler serves the RPCs and the HTTP requests of a Server.
type handler struct {
	jobworkerv1pb.UnimplementedJobWorkerServer
	jobs         *job.Manager
	httpStreams  chan struct{} // holds a token per HTTP output stream in progress
	writeTimeout time.Duration // httpWriteTimeout; a field so that tests can shorten it
	stopTimeout  time.Duration // stopTimeout; a field so that tests can shorten it
	grpcChunk    int           // grpcChunk; a field so that BenchmarkStream can vary it
	httpChunk    int           // httpChunk; a field so that BenchmarkStream can vary it
}

// New returns a Server for m's jobs. Both ports use cfg, from tlsconfig.Server. The gRPC
// port refuses a client that does not negotiate ALPN "h2" (grpc-go enforces it), and the
// HTTP port refuses one that offers only "h2", so a client of one port cannot talk to the
// other.
func New(m *job.Manager, cfg *tls.Config) *Server {
	h := &handler{
		jobs:         m,
		httpStreams:  make(chan struct{}, maxHTTPStreams),
		writeTimeout: httpWriteTimeout,
		stopTimeout:  stopTimeout,
		grpcChunk:    grpcChunk,
		httpChunk:    httpChunk,
	}
	// No stats handler or tracing: StreamOutput reuses its buffer as soon as Send returns,
	// which is safe only if nothing holds on to the message after Send has encoded it.
	// TODO: end a gRPC stream at its cert's expiry even if the client has stopped reading.
	// Today it outlives the expiry, since a blocked Send ignores the stream's deadline. See
	// "Out of scope" in the design.
	// TODO: cap open connections on both ports: a listener whose Accept waits while N
	// connections are open, as x/net's netutil.LimitListener does.
	g := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(cfg)),
		grpc.ConnectionTimeout(handshakeTimeout),
		grpc.UnaryInterceptor(unaryIdentity),
		grpc.StreamInterceptor(streamIdentity),
		grpc.MaxConcurrentStreams(grpcStreamsPerConn),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: keepaliveTime, Timeout: keepaliveTimeout}),
	)
	jobworkerv1pb.RegisterJobWorkerServer(g, h)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/jobs/{id}/output", h.serveOutput)
	var http1 http.Protocols
	http1.SetHTTP1(true)
	hs := &http.Server{
		Handler:           refuseBody(mux),
		TLSConfig:         cfg,
		Protocols:         &http1,
		ReadHeaderTimeout: handshakeTimeout,
	}
	// One request per connection, which is all the CLI makes, so no idle connection
	// outlives its request.
	hs.SetKeepAlivesEnabled(false)

	return &Server{h: h, grpc: g, http: hs}
}

// Serve serves gRPC on grpcLn and HTTP on httpLn until Shutdown, or until either fails.
// It returns the first error, or nil after Shutdown; call Shutdown either way. Each
// server closes its listener when it stops.
func (s *Server) Serve(grpcLn, httpLn net.Listener) error {
	done := make(chan error, 2)
	go func() { done <- s.grpc.Serve(grpcLn) }()
	go func() { done <- s.http.ServeTLS(httpLn, "", "") }()
	err := <-done
	if errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, http.ErrServerClosed) {
		return nil
	}

	return err
}

// Shutdown stops both servers. They stop accepting connections and let the RPCs and
// requests in progress finish until ctx ends. Then every remaining connection is closed,
// which ends its handlers' contexts and fails their writes and Sends, and Shutdown returns
// an error. It still waits for every gRPC handler to return, because grpc-go's
// GracefulStop always waits for its handlers; Stop only closes the connections that
// GracefulStop waits for. Every gRPC handler returns once its context ends or a Send
// fails, except a Start stuck in exec (see Start). Shutdown does not wait for the HTTP
// handlers of the closed connections. Call it after the Manager's Shutdown, which ends
// every output stream, so that only clients that stopped reading are cut off.
func (s *Server) Shutdown(ctx context.Context) error {
	grpcDone := make(chan struct{})
	go func() {
		s.grpc.GracefulStop()
		close(grpcDone)
	}()
	var errs []error
	if err := s.http.Shutdown(ctx); err != nil {
		errs = append(errs, fmt.Errorf("server: HTTP shutdown: %w", err))
		if err := s.http.Close(); err != nil {
			errs = append(errs, fmt.Errorf("server: HTTP close: %w", err))
		}
	}
	select {
	case <-grpcDone:
	case <-ctx.Done():
	}
	// Check grpcDone again: the select above may have picked ctx.Done when both were
	// ready, and a graceful stop that did finish is not an error.
	select {
	case <-grpcDone:
	default:
		s.grpc.Stop()
		<-grpcDone
		errs = append(errs, fmt.Errorf("server: gRPC graceful stop: %w", ctx.Err()))
	}

	return errors.Join(errs...)
}

// refuseBody replies 400 to any request with a body, before routing. After a handler
// returns, net/http reads up to 256 KiB of the unread body with no deadline, so a client
// that never sends it would hold the connection open; and while a handler runs, net/http
// notices that the client has gone only once the body has been read. The read deadline in
// the past fails that read at once, and the connection closes after the response.
func refuseBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			http.Error(w, "request has a body", http.StatusBadRequest)

			return
		}
		next.ServeHTTP(w, r)
	})
}

// identityKey is the context key of the caller's identity in an RPC's context.
type identityKey struct{}

// errCertExpired is the cause set on a stream's context when the client's certificate
// expires while the stream runs. A call that starts after the expiry is refused by
// identify instead.
var errCertExpired = errors.New("client certificate expired")

// unaryIdentity refuses a unary RPC from a client without a valid identity, and passes
// the identity to the handler in its context. Checking at the start is enough: Stop, the
// only unary RPC that waits, waits at most stopTimeout, and cutting it off at the expiry
// would report a failure for a job that is being stopped anyway.
func unaryIdentity(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	who, _, err := peerIdentity(ctx)
	if err != nil {
		return nil, err
	}

	return handler(context.WithValue(ctx, identityKey{}, who), req)
}

// streamIdentity is unaryIdentity for streaming RPCs, except that the stream's context
// ends when the client's certificate expires.
func streamIdentity(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	who, notAfter, err := peerIdentity(ss.Context())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithDeadlineCause(ss.Context(), notAfter, errCertExpired)
	defer cancel()
	err = handler(srv, identifiedStream{ss, context.WithValue(ctx, identityKey{}, who)})

	return certError(ctx, err)
}

// certError returns the error to send for a stream that ended with err, given its context
// ctx. If the stream failed because the client's certificate expired, that is
// PermissionDenied. Otherwise it is err, so that the client's own deadline still reads as
// DeadlineExceeded.
func certError(ctx context.Context, err error) error {
	if err != nil && errors.Is(context.Cause(ctx), errCertExpired) {
		return status.Error(codes.PermissionDenied, errCertExpired.Error())
	}

	return err
}

// identifiedStream is a server stream with a new context that carries the caller's
// identity. Wrapping the stream is the only way gRPC offers to give a stream handler a new
// context.
type identifiedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s identifiedStream) Context() context.Context { return s.ctx }

// peerIdentity returns the identity of the client of the RPC in ctx and when its
// certificate expires, or a PermissionDenied error.
func peerIdentity(ctx context.Context) (identity, time.Time, error) {
	var cs *tls.ConnectionState
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok {
			cs = &info.State
		}
	}
	who, notAfter, err := identify(cs)
	if err != nil {
		return identity{}, time.Time{}, status.Error(codes.PermissionDenied, err.Error())
	}

	return who, notAfter, nil
}

// authorize returns the status of job id if who may act on it. For someone else's job it
// returns job.ErrNotFound, exactly as for an unknown job, so that a caller cannot tell
// whether another user's job exists.
func (h *handler) authorize(who identity, id string) (job.Status, error) {
	st, err := h.jobs.Status(id)
	if err != nil {
		return job.Status{}, err
	}
	if !who.mayAccess(st.Owner) {
		return job.Status{}, job.ErrNotFound
	}

	return st, nil
}

// Start runs a job owned by the caller.
//
// TODO: no cap on jobs per user; count them per owner in job.Manager.Start and release in
// the waiter. See "Out of scope" in the design.
//
// TODO: an exec stuck on a hung mount holds this handler and Server.Shutdown; exec on a
// goroutine the Manager owns. See "Out of scope" in the design.
func (h *handler) Start(ctx context.Context, req *jobworkerv1pb.StartRequest) (*jobworkerv1pb.StartResponse, error) {
	who := ctx.Value(identityKey{}).(identity)
	id, err := h.jobs.Start(ctx, who.user, req.GetArgv())
	if err != nil {
		return nil, grpcError(err)
	}

	return &jobworkerv1pb.StartResponse{JobId: id}, nil
}

// Stop terminates a job and returns once it has ended. It waits at most h.stopTimeout,
// then fails with DeadlineExceeded; that ends only the wait, not the termination.
func (h *handler) Stop(ctx context.Context, req *jobworkerv1pb.StopRequest) (*jobworkerv1pb.StopResponse, error) {
	who := ctx.Value(identityKey{}).(identity)
	if _, err := h.authorize(who, req.GetJobId()); err != nil {
		return nil, grpcError(err)
	}
	ctx, cancel := context.WithTimeout(ctx, h.stopTimeout)
	defer cancel()
	if err := h.jobs.Stop(ctx, req.GetJobId()); err != nil {
		return nil, grpcError(err)
	}

	return &jobworkerv1pb.StopResponse{}, nil
}

// Status returns the status of a job.
func (h *handler) Status(ctx context.Context, req *jobworkerv1pb.StatusRequest) (*jobworkerv1pb.StatusResponse, error) {
	who := ctx.Value(identityKey{}).(identity)
	st, err := h.authorize(who, req.GetJobId())
	if err != nil {
		return nil, grpcError(err)
	}

	return statusResponse(st), nil
}

// StreamOutput sends a job's output from its first byte until it ends.
func (h *handler) StreamOutput(req *jobworkerv1pb.StreamOutputRequest, stream grpc.ServerStreamingServer[jobworkerv1pb.OutputChunk]) error {
	ctx := stream.Context()
	who := ctx.Value(identityKey{}).(identity)
	if _, err := h.authorize(who, req.GetJobId()); err != nil {
		return grpcError(err)
	}
	out, err := h.jobs.Output(ctx, req.GetJobId())
	if err != nil {
		return grpcError(err)
	}
	// One buffer and one message serve the whole stream. Send has encoded the message by
	// the time it returns, and the server has no stats handler or tracing that could keep
	// it.
	buf := make([]byte, h.grpcChunk)
	chunk := new(jobworkerv1pb.OutputChunk)
	for {
		n, err := out.Read(buf)
		if n > 0 {
			chunk.Data = buf[:n]
			if err := stream.Send(chunk); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return grpcError(err)
		}
	}
}

// serveOutput serves GET /v1/jobs/{id}/output: the job's output from its first byte until
// the job ends, as a chunked body. After the last byte comes the Job-Output trailer:
// "eof" if the body holds all the output, or "data-loss" if output was lost past the cap
// or a failed save. A body without the trailer is incomplete, for example because the
// client's certificate expired first.
func (h *handler) serveOutput(w http.ResponseWriter, r *http.Request) {
	who, notAfter, err := identify(r.TLS)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)

		return
	}
	// Checked here, not with a "GET" mux pattern, which would also route HEAD here.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

		return
	}
	id := r.PathValue("id")
	// authorize fails only for an unknown job or someone else's; both read as not found.
	if _, err := h.authorize(who, id); err != nil {
		http.Error(w, "job not found", http.StatusNotFound)

		return
	}
	select {
	case h.httpStreams <- struct{}{}:
		defer func() { <-h.httpStreams }()
	default:
		http.Error(w, "too many output streams", http.StatusServiceUnavailable)

		return
	}
	ctx, cancel := context.WithDeadlineCause(r.Context(), notAfter, errCertExpired)
	defer cancel()
	out, err := h.jobs.Output(ctx, id)
	if err != nil {
		http.Error(w, "job not found", http.StatusNotFound)

		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Trailer", "Job-Output")
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(h.writeTimeout)); err != nil {
		return
	}
	// Send the headers now, not with the first output, which may take long to arrive.
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return
	}
	buf := make([]byte, h.httpChunk)
	for {
		n, err := out.Read(buf)
		// A deadline for each write, set after Read returns, so that waiting for output
		// does not count. The last one also covers the final chunk and the trailer, which
		// net/http writes after this handler returns.
		if err := rc.SetWriteDeadline(time.Now().Add(h.writeTimeout)); err != nil {
			return
		}
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
		}
		switch {
		case err == io.EOF:
			w.Header().Set("Job-Output", "eof")

			return
		case errors.Is(err, job.ErrOutputLost):
			w.Header().Set("Job-Output", "data-loss")

			return
		case err != nil:
			// The body ends without the trailer, which the client reads as incomplete.
			// Log only if the request's context is still live: otherwise the client left
			// or the server closed the connection, which is not worth a log line.
			if r.Context().Err() == nil {
				if cause := context.Cause(ctx); cause != nil {
					err = cause
				}
				log.Printf("server: output of job %s for %s: %v", id, who.user, err)
			}

			return
		}
		// Flush, so that short output does not sit in net/http's buffer waiting for more.
		if err := rc.Flush(); err != nil {
			return
		}
	}
}

// grpcError maps an error from the Manager or an output reader to a gRPC status error.
// The errors it logs, it logs with %q, so that each takes one line: the error of a failed
// exec holds the client's argv[0], which may hold newlines.
func grpcError(err error) error {
	var code codes.Code
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, job.ErrNotFound):
		// A fixed message, without the ID, so that someone else's job reads exactly as an
		// unknown one does.
		return status.Error(codes.NotFound, "job not found")
	case errors.Is(err, job.ErrInvalid):
		code = codes.InvalidArgument
	case errors.Is(err, job.ErrEnded):
		code = codes.FailedPrecondition
	case errors.Is(err, job.ErrNoUIDs):
		code = codes.ResourceExhausted
	case errors.Is(err, job.ErrShutdown):
		code = codes.Unavailable
	case errors.Is(err, job.ErrOutputLost):
		log.Printf("server: %q", err)

		return status.Error(codes.DataLoss, "output lost")
	default:
		// Log the details and send a generic message: the error can name cgroup and
		// file paths, which are the server's business, not the client's.
		log.Printf("server: %q", err)

		return status.Error(codes.Internal, "internal error")
	}

	return status.Error(code, err.Error())
}

// statusResponse returns st as a StatusResponse.
func statusResponse(st job.Status) *jobworkerv1pb.StatusResponse {
	resp := &jobworkerv1pb.StatusResponse{
		State:     jobState(st.State),
		StartedAt: timestamppb.New(st.Started),
		Owner:     st.Owner,
	}
	if st.State == job.Running {
		return resp
	}
	resp.EndedAt = timestamppb.New(st.Ended)
	if st.Signal != 0 {
		resp.Termination = &jobworkerv1pb.StatusResponse_Signal{Signal: int32(st.Signal)}
	} else {
		resp.Termination = &jobworkerv1pb.StatusResponse_ExitCode{ExitCode: int32(st.ExitCode)}
	}

	return resp
}

// jobState returns the API's name for s.
func jobState(s job.State) jobworkerv1pb.JobState {
	switch s {
	case job.Running:
		return jobworkerv1pb.JobState_JOB_STATE_RUNNING
	case job.Exited:
		return jobworkerv1pb.JobState_JOB_STATE_EXITED
	case job.Signaled:
		return jobworkerv1pb.JobState_JOB_STATE_SIGNALED
	case job.Stopped:
		return jobworkerv1pb.JobState_JOB_STATE_STOPPED
	case job.Killed:
		return jobworkerv1pb.JobState_JOB_STATE_KILLED
	}

	return jobworkerv1pb.JobState_JOB_STATE_UNSPECIFIED
}
