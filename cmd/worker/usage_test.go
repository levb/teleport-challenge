package main

import (
	"bytes"
	"context"
	"testing"
)

func TestUsage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	for _, tt := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"-h"}, 0},
		{"logs-help", []string{"logs", "-h"}, 0},
		{"no-command", nil, 2},
		{"unknown-command", []string{"list"}, 2},
		{"unknown-flag", []string{"--cert", "bob.crt", "status", "x"}, 2},
		{"flag-without-value", []string{"--user"}, 2},
		{"start-no-argv", []string{"start"}, 2},
		{"start-empty-argv", []string{"start", "--"}, 2},
		{"stop-no-id", []string{"stop"}, 2},
		{"stop-two-ids", []string{"stop", "x", "y"}, 2},
		{"status-no-id", []string{"status"}, 2},
		{"status-two-ids", []string{"status", "x", "y"}, 2},
		{"logs-no-id", []string{"logs"}, 2},
		{"logs-http-no-id", []string{"logs", "--http"}, 2},
		{"logs-two-ids", []string{"logs", "x", "y"}, 2},
		{"logs-unknown-flag", []string{"logs", "--follow", "x"}, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(ctx, grpcAddr, httpAddr, certDir, tt.args, &stdout, &stderr); code != tt.code || stdout.Len() > 0 || stderr.Len() == 0 {
				t.Errorf("worker %q = exit %d, stdout %q, stderr %q; want exit %d, usage on stderr only", tt.args, code, stdout.Bytes(), stderr.Bytes(), tt.code)
			}
		})
	}
}
