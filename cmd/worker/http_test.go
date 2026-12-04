package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestHTTPLogs runs logs --http against a fake server, to cover body endings the real
// server reaches only past its 1 GiB output cap, at a cert's expiry, or on a dropped
// connection, and a redirect, which the real server never sends. The job ID tells the fake
// what to do.
func TestHTTPLogs(t *testing.T) {
	p := newPKI(t)
	ctx, cancel := context.WithTimeout(context.Background(), hangGuard)
	defer cancel()
	output := []byte("out\x00\xff\n")
	var redirected atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/jobs/{id}/output", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if id == "redirect" {
			http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)

			return
		}
		w.Header().Set("Trailer", "Job-Output")
		w.Write(output)
		if id == "cut-off" {
			// Send the output, then drop the connection in the middle of the body.
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		if id != "no-trailer" {
			w.Header().Set("Job-Output", id)
		}
	})
	mux.HandleFunc("/elsewhere", func(http.ResponseWriter, *http.Request) { redirected.Store(true) })
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = p.server(t, p.serverCA, "localhost")
	srv.StartTLS()
	defer srv.Close()
	addr := fmt.Sprintf("localhost:%d", srv.Listener.Addr().(*net.TCPAddr).Port)

	tests := []struct {
		id     string
		code   int
		stdout []byte
		want   []string // in the error line, if code is 1
	}{
		{"eof", 0, output, nil},
		{"data-loss", 1, output, []string{"data-loss"}},
		{"no-trailer", 1, output, nil},
		{"cut-off", 1, output, []string{"reading output"}},
		{"redirect", 1, nil, []string{"301"}},
	}
	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(ctx, addr, addr, p.dir, []string{"logs", "--http", tt.id}, &stdout, &stderr)
			if code != tt.code || !bytes.Equal(stdout.Bytes(), tt.stdout) {
				t.Errorf("exit %d, stdout %q; want exit %d, stdout %q", code, stdout.Bytes(), tt.code, tt.stdout)
			}
			if tt.code == 0 {
				if stderr.Len() > 0 {
					t.Errorf("stderr %q; want nothing", stderr.Bytes())
				}

				return
			}
			checkLine(t, stderr.Bytes(), tt.want...)
		})
	}
	if redirected.Load() {
		t.Error("the CLI followed the redirect")
	}
}
