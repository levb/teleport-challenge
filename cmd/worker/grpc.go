package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	jobworkerv1pb "github.com/levb/job-worker/api/v1"
)

// start starts argv as a job and prints its ID.
//
// TODO: a start interrupted after the server acted loses its ID; let the client pick the
// ID. See "Out of scope" in the design.
func start(ctx context.Context, c jobworkerv1pb.JobWorkerClient, argv []string, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, unaryTimeout)
	defer cancel()
	resp, err := c.Start(ctx, &jobworkerv1pb.StartRequest{Argv: argv})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, resp.GetJobId())

	return err
}

// stop stops job id; the server returns once the job has ended.
func stop(ctx context.Context, c jobworkerv1pb.JobWorkerClient, id string) error {
	ctx, cancel := context.WithTimeout(ctx, stopTimeout)
	defer cancel()
	_, err := c.Stop(ctx, &jobworkerv1pb.StopRequest{JobId: id})

	return err
}

// printStatus prints the status of job id as key: value lines, with times in RFC 3339,
// in UTC, to the second. The exit code or signal and the end time are there once the job
// has ended.
func printStatus(ctx context.Context, c jobworkerv1pb.JobWorkerClient, id string, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, unaryTimeout)
	defer cancel()
	resp, err := c.Status(ctx, &jobworkerv1pb.StatusRequest{JobId: id})
	if err != nil {
		return err
	}
	// Built first and written once, so that a failed write is one error to return.
	var b strings.Builder
	fmt.Fprintf(&b, "state: %s\n", strings.TrimPrefix(resp.GetState().String(), "JOB_STATE_"))
	switch t := resp.GetTermination().(type) {
	case *jobworkerv1pb.StatusResponse_ExitCode:
		fmt.Fprintf(&b, "exit code: %d\n", t.ExitCode)
	case *jobworkerv1pb.StatusResponse_Signal:
		fmt.Fprintf(&b, "signal: %d\n", t.Signal)
	}
	fmt.Fprintf(&b, "owner: %s\n", resp.GetOwner())
	fmt.Fprintf(&b, "started: %s\n", resp.GetStartedAt().AsTime().Format(time.RFC3339))
	if resp.GetEndedAt() != nil {
		fmt.Fprintf(&b, "ended: %s\n", resp.GetEndedAt().AsTime().Format(time.RFC3339))
	}
	_, err = io.WriteString(stdout, b.String())

	return err
}

// logs writes the output of job id to stdout over gRPC, each chunk as it arrives, until
// the job ends.
func logs(ctx context.Context, c jobworkerv1pb.JobWorkerClient, id string, stdout io.Writer) error {
	stream, err := c.StreamOutput(ctx, &jobworkerv1pb.StreamOutputRequest{JobId: id})
	if err != nil {
		return err
	}
	for {
		chunk, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := stdout.Write(chunk.GetData()); err != nil {
			return fmt.Errorf("writing output: %w", err)
		}
	}
}
