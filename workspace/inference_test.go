package workspace

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeHive serves every request on one tunnel stream and echoes the body, so a
// test can see both what crossed the socket and that the stream round-trips.
func fakeHive(requests *atomic.Int64) inferenceDialer {
	return func(string) (io.ReadWriteCloser, error) {
		proxySide, hiveSide := net.Pipe()
		requests.Add(1)
		go func() {
			defer hiveSide.Close()
			reader := bufio.NewReader(hiveSide)
			for {
				req, err := http.ReadRequest(reader)
				if err != nil {
					return
				}
				body, _ := io.ReadAll(req.Body)
				_ = req.Body.Close()
				payload := "echo:" + string(body)
				resp := &http.Response{
					StatusCode:    http.StatusOK,
					Status:        "200 OK",
					ProtoMajor:    1,
					ProtoMinor:    1,
					Header:        http.Header{"Content-Type": []string{"text/plain"}},
					Body:          io.NopCloser(strings.NewReader(payload)),
					ContentLength: int64(len(payload)),
				}
				if resp.Write(hiveSide) != nil {
					return
				}
			}
		}()
		return proxySide, nil
	}
}

func proxyClient(t *testing.T, path string) *http.Client {
	t.Helper()
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
}

// A harness request crosses the socket and comes back as an HTTP response; the
// stream is opened with the workspace id and carries the body unchanged.
func TestInferenceProxyForwardsOneRequest(t *testing.T) {
	var requests atomic.Int64
	proxy, err := newInferenceProxy("ws_1", fakeHive(&requests))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	client := proxyClient(t, proxy.path)
	defer client.CloseIdleConnections()

	resp, err := client.Post("http://workspace/v1/responses", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != `echo:{"model":"m"}` {
		t.Fatalf("response = %d %q %v", resp.StatusCode, body, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("tunnel streams = %d, want 1", requests.Load())
	}
}

// The proxy is the Provider's side of the trust boundary: a sandbox cannot
// reach any path or method the official harnesses do not use.
func TestInferenceProxyRefusesOtherRequests(t *testing.T) {
	var requests atomic.Int64
	proxy, err := newInferenceProxy("ws_1", fakeHive(&requests))
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	client := proxyClient(t, proxy.path)
	defer client.CloseIdleConnections()

	resp, err := client.Post("http://workspace/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want 404", resp.StatusCode)
	}
	req, err := http.NewRequest(http.MethodGet, "http://workspace/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", resp.StatusCode)
	}
	if requests.Load() != 0 {
		t.Fatalf("refused requests opened %d tunnel streams", requests.Load())
	}
}
