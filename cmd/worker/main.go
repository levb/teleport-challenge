// Command worker is the CLI of the job worker: it starts and stops jobs on the
// worker-server at localhost:8443, prints their status, and streams their output, over
// mutual TLS with the certificates cmd/certgen writes to certs/dev/. Its one flag, --user,
// picks the identity to present: alice (the default), bob, or admin. Run it with no
// arguments for usage.
//
// It exits 0 on success, 2 on a usage error, and 130 when interrupted. Any other failure
// prints one line on stderr, naming the gRPC code or HTTP status and the server's
// message, and exits 1.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	jobworkerv1pb "github.com/levb/job-worker/api/v1"
	"github.com/levb/job-worker/tlsconfig"
)

// TODO: Add configuration system.
// Consider using a CLI library to support both environment variables and reasonable
// default values, for example https://github.com/alecthomas/kingpin
const (
	grpcAddr = "localhost:8443"
	httpAddr = "localhost:8444" // for logs --http
	// certDir holds server-ca.crt, the CA that signs the server's cert, and a cert and key
	// for each user.
	certDir = "certs/dev"

	unaryTimeout = 5 * time.Second  // for start and status
	stopTimeout  = 15 * time.Second // for stop: the server waits up to 5s before SIGKILL
	// httpTimeout bounds the dial and the TLS handshake of logs --http, and the wait for
	// the response headers, which the server sends before any output. The body has no
	// deadline.
	httpTimeout = 10 * time.Second

	// exitInterrupted is the exit code when ctx ends, as on Ctrl-C. It is 128+SIGINT, the
	// code a shell reports for a process killed by SIGINT.
	exitInterrupted = 130
)

const usage = `usage: worker [--user name] <command> [args]

commands:
  start -- <path> [args...]  start a job and print its ID
  stop <id>                  stop a job and all its processes
  status <id>                print a job's status
  logs [--http] <id>         print a job's output from its start until it ends

flags:
`

// Not tested: a second signal (e2e sends one); it needs a subprocess with a stalled
// stdout.
func main() {
	ctx, stopSignalIntercept := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// The first signal cancels ctx and restores the default action, so that a second one
	// kills the CLI even if it is stuck where ctx does not reach, such as a write to a
	// stalled stdout.
	context.AfterFunc(ctx, stopSignalIntercept)
	code := run(ctx, grpcAddr, httpAddr, certDir, os.Args[1:], os.Stdout, os.Stderr)
	stopSignalIntercept()
	os.Exit(code)
}

// run runs the CLI with args, which exclude the program name, against the server at
// grpcAddr and httpAddr, with the certs in certDir, and returns its exit code.
func run(ctx context.Context, grpcAddr, httpAddr, certDir string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	user := fs.String("user", "alice", "act as the user `name`, presenting "+filepath.Join(certDir, "<name>.crt")+" and <name>.key (0600).\n"+
		"It picks an identity for authorization (admin, alice, bob), not configuration.")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() == 0 {
		fs.Usage()

		return 2
	}

	cmd := fs.Arg(0)
	switch cmd {
	case "start", "stop", "status", "logs":
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", cmd)
		fs.Usage()

		return 2
	}
	cmdFlags := flag.NewFlagSet("worker "+cmd, flag.ContinueOnError)
	cmdFlags.SetOutput(stderr)
	cmdFlags.Usage = fs.Usage
	var useHTTP bool
	if cmd == "logs" {
		cmdFlags.BoolVar(&useHTTP, "http", false, "")
	}
	if err := cmdFlags.Parse(fs.Args()[1:]); err != nil {
		return parseExit(err)
	}
	cmdArgs := cmdFlags.Args()
	if cmd == "start" && len(cmdArgs) == 0 || cmd != "start" && len(cmdArgs) != 1 {
		fmt.Fprintf(stderr, "wrong number of arguments for %s\n", cmd)
		fs.Usage()

		return 2
	}

	cfg, err := tlsconfig.Client(
		filepath.Join(certDir, *user+".crt"),
		filepath.Join(certDir, *user+".key"),
		filepath.Join(certDir, "server-ca.crt"),
	)
	if err != nil {
		return exitCode(ctx, err, stderr)
	}
	if useHTTP {
		return exitCode(ctx, httpLogs(ctx, cfg, httpAddr, cmdArgs[0], stdout), stderr)
	}
	// passthrough: Go's dialer resolves the name and tries each address until one connects,
	// as net/http does. gRPC's default resolver can report the first address's error, such
	// as "connection refused" from ::1 when the server listens on 127.0.0.1 only, in place
	// of the TLS error from the address that answered.
	conn, err := grpc.NewClient("passthrough:///"+grpcAddr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		return exitCode(ctx, err, stderr)
	}
	defer conn.Close()
	c := jobworkerv1pb.NewJobWorkerClient(conn)
	switch cmd {
	case "start":
		err = start(ctx, c, cmdArgs, stdout)
	case "stop":
		err = stop(ctx, c, cmdArgs[0])
	case "status":
		err = printStatus(ctx, c, cmdArgs[0], stdout)
	case "logs":
		err = logs(ctx, c, cmdArgs[0], stdout)
	}

	return exitCode(ctx, err, stderr)
}

// parseExit returns the exit code for err from a FlagSet's Parse, which has already
// printed the error and the usage: 0 for -h, as flag.ExitOnError does, and 2 otherwise.
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}

	return 2
}

// exitCode returns the exit code for err, the result of a command run with ctx, and
// prints err, if any, as one line on stderr. If ctx has ended, as on Ctrl-C, it prints
// nothing, since the user asked the command to stop.
func exitCode(ctx context.Context, err error, stderr io.Writer) int {
	switch {
	case err == nil:
		return 0
	case ctx.Err() != nil:
		return exitInterrupted
	}
	msg := err.Error()
	if s, ok := status.FromError(err); ok {
		msg = s.Code().String() + ": " + s.Message()
	}
	// Job output goes to stdout untouched; this is only the error line. The error can
	// quote text from a server we have not verified: if our server is down, any local user
	// can listen on its port, and a TLS failure quotes the names in that impostor's
	// certificate. Replace unprintable characters, so that text cannot send terminal
	// control codes or add fake lines.
	fmt.Fprintf(stderr, "worker: %s\n", strings.Map(printable, msg))

	return 1
}

// printable returns r if it is printable, and '?' otherwise.
func printable(r rune) rune {
	if unicode.IsPrint(r) {
		return r
	}

	return '?'
}
