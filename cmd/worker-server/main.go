//go:build linux

// Command worker-server runs jobs for clients of the JobWorker gRPC API on localhost:8443,
// and serves their output over HTTP/1.1 on localhost:8444 too, both over mutual TLS with
// the certificates cmd/certgen writes to certs/dev/. It must run as root.
//
// SIGINT or SIGTERM stops every job and then the server. A second signal kills the server
// at once and leaves the jobs' cgroups behind; the next start refuses to run until they
// are removed.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/levb/job-worker/cgroup"
	"github.com/levb/job-worker/job"
	"github.com/levb/job-worker/server"
	"github.com/levb/job-worker/tlsconfig"
)

// TODO: Add configuration system.
const (
	grpcAddr = "localhost:8443"
	httpAddr = "localhost:8444"
	certDir  = "certs/dev"

	// jobsShutdownTimeout bounds the Manager's Shutdown: twice the 5s the Manager waits
	// between a job's SIGTERM and its SIGKILL.
	jobsShutdownTimeout = 10 * time.Second
	// stopGrace is how long clients may finish their RPCs and requests at shutdown
	// before their connections are closed.
	stopGrace = 5 * time.Second
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

// Not tested: signal handling and shutdown bounds; run would need to take its listeners
// and a signal channel.
func run() error {
	cfg, err := tlsconfig.Server(
		filepath.Join(certDir, "server.crt"),
		filepath.Join(certDir, "server.key"),
		filepath.Join(certDir, "client-ca.crt"),
	)
	if err != nil {
		return err
	}
	grpcLn, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return err
	}
	httpLn, err := net.Listen("tcp", httpAddr)
	if err != nil {
		grpcLn.Close()

		return err
	}
	m, err := job.NewManager(cgroup.DefaultRoot)
	if err != nil {
		grpcLn.Close()
		httpLn.Close()

		return err
	}
	s := server.New(m, cfg)

	ctx, stopSignalIntercept := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignalIntercept()
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve(grpcLn, httpLn) }()
	log.Printf("serving gRPC on %s and HTTP on %s", grpcAddr, httpAddr)

	var errs []error
	select {
	case <-ctx.Done():
		log.Print("shutting down")
	case err := <-serveDone:
		errs = append(errs, err)
	}
	// Restore the default action, so that a second signal kills the server at once,
	// during the shutdown below.
	stopSignalIntercept()

	// Shut down the jobs first, which ends every output stream. Then the servers need to
	// wait only for clients that stopped reading.
	jobsCtx, cancel := context.WithTimeout(context.Background(), jobsShutdownTimeout)
	defer cancel()
	if err := m.Shutdown(jobsCtx); err != nil {
		errs = append(errs, err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), stopGrace)
	defer cancel()
	if err := s.Shutdown(stopCtx); err != nil {
		errs = append(errs, err)
	}

	return errors.Join(errs...)
}
