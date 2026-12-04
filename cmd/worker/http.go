package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
)

// httpReadSize is the size of the buffer that logs --http reads the body into. It is the
// size of the server's writes (httpChunk in package server), and the size that the client
// in the server's BenchmarkStream reads with.
const httpReadSize = 256 << 10

// httpLogs does what logs does, over the HTTP port at addr. The body is complete only if
// the Job-Output trailer follows it: "eof" means all the output arrived, and "data-loss"
// means all the saved output arrived but the rest was lost.
func httpLogs(ctx context.Context, cfg *tls.Config, addr, id string, stdout io.Writer) error {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: httpTimeout}).DialContext,
		TLSClientConfig:       cfg,
		TLSHandshakeTimeout:   httpTimeout,
		ResponseHeaderTimeout: httpTimeout,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+addr+"/v1/jobs/"+url.PathEscape(id)+"/output", nil)
	if err != nil {
		return err
	}

	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { // Do not follow redirects
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))

		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	buf := make([]byte, httpReadSize)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, err := stdout.Write(buf[:n]); err != nil {
				return fmt.Errorf("writing output: %w", err)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading output: %w", err)
		}
	}
	switch resp.Trailer.Get("Job-Output") {
	case "eof":
		return nil
	case "data-loss":
		return errors.New("output lost past what was saved (Job-Output: data-loss)")
	}

	return errors.New("output incomplete: no Job-Output trailer")
}
