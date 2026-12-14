package bee

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// codexUpstream is a TLS listener that stands in for OpenAI's hosts. It
// offers h2 first, as chatgpt.com does, records what each handshake offered
// and each request's head and body as written, and answers by path.
type codexUpstream struct {
	listener net.Listener
	roots    *x509.CertPool
	mu       sync.Mutex
	offered  [][]string
	heads    []string
	bodies   []string
}

func newCodexUpstream(t *testing.T, answers map[string]string) *codexUpstream {
	t.Helper()
	donor := httptest.NewTLSServer(nil)
	t.Cleanup(donor.Close)
	upstream := &codexUpstream{roots: x509.NewCertPool()}
	upstream.roots.AddCert(donor.Certificate())
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: donor.TLS.Certificates,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			upstream.mu.Lock()
			upstream.offered = append(upstream.offered, hello.SupportedProtos)
			upstream.mu.Unlock()
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	upstream.listener = listener
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				head, length := "", 0
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					head += line
					if line == "\r\n" {
						break
					}
					if value, ok := strings.CutPrefix(line, "content-length: "); ok {
						length, _ = strconv.Atoi(strings.TrimSpace(value))
					}
				}
				body := make([]byte, length)
				if _, err := io.ReadFull(reader, body); err != nil {
					return
				}
				upstream.mu.Lock()
				upstream.heads, upstream.bodies = append(upstream.heads, head), append(upstream.bodies, string(body))
				upstream.mu.Unlock()
				io.WriteString(conn, answers[strings.Split(strings.Fields(head)[1], "?")[0]])
			}()
		}
	}()
	return upstream
}

// transport carries every request to the upstream, whatever host it names,
// and trusts the upstream's certificate, which is httptest's.
func (u *codexUpstream) transport() *codexWireTransport {
	return &codexWireTransport{
		tls: &tls.Config{RootCAs: u.roots, ServerName: "example.com"},
		dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, u.listener.Addr().String())
		},
	}
}

func gzipped(t *testing.T, text string) string {
	t.Helper()
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	io.WriteString(writer, text)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func zstded(t *testing.T, text string) string {
	t.Helper()
	encoder, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	return string(encoder.EncodeAll([]byte(text), nil))
}

// chunked is body in chunked transfer coding, as chatgpt.com answers.
func chunked(body string) string {
	return fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(body), body)
}

// Bee's requests to OpenAI carry Codex's User-Agent, so they leave the way
// Codex's do. Codex 0.174.0 offered, on 2026-12-08, no ALPN protocol, and
// wrote the models and usage requests as the heads below, byte for byte but
// for its own originator and User-Agent; the refresh is as its source builds
// it. The upstream here offers h2 first, as chatgpt.com does, and answers in
// the codings and framing chatgpt.com uses.
func TestCodexRequestsLeaveAsTheCLISendsThem(t *testing.T) {
	const models, usage = `{"models":[{"slug":"gpt-6-luna"}]}`, `{"plan_type":"plus"}`
	upstream := newCodexUpstream(t, map[string]string{
		"/backend-api/codex/models": "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: keep-alive\r\nContent-Encoding: gzip\r\n\r\n" + chunked(gzipped(t, models)),
		"/backend-api/wham/usage":   "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\nConnection: keep-alive\r\nContent-Encoding: zstd\r\n\r\n" + chunked(zstded(t, usage)),
		"/oauth/token":              "HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var credential codexCredential
	credential.Secret.Token, credential.AccountID, credential.refreshToken = "synthetic-access", "account-1", "synthetic-refresh"
	source := capabilitySource{transport: upstream.transport(), version: "0.174.0"}

	var listed struct {
		Models []struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if failure, _, _ := source.query(ctx, credential, "/backend-api/codex/models?client_version=0.174.0", &listed); failure != "" || len(listed.Models) != 1 || listed.Models[0].Slug != "gpt-6-luna" {
		t.Fatalf("models: %+v, %q", listed, failure)
	}
	var used struct {
		Plan string `json:"plan_type"`
	}
	if failure, _, _ := source.query(ctx, credential, "/backend-api/wham/usage", &used); failure != "" || used.Plan != "plus" {
		t.Fatalf("usage: %+v, %q", used, failure)
	}
	// The stand-in refuses the refresh; what matters here is how it was asked.
	if _, err := refreshCodex(ctx, credential, upstream.transport(), "0.174.0"); !errors.Is(err, errRefreshRecovery) {
		t.Fatalf("refresh: %v", err)
	}

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	agent := "codex_cli_rs/0.174.0" + codexUserAgentSuffix()
	// The token carries no expiry here, so it counts as expiring.
	const refresh = `{"client_id":"app_EMoamEEZ73f0CkXaXp7hrann","grant_type":"refresh_token","refresh_reason":"proactive_expiry","refresh_token":"synthetic-refresh"}`
	want := []string{
		"GET /backend-api/codex/models?client_version=0.174.0 HTTP/1.1\r\n" +
			"version: 0.174.0\r\n" +
			"authorization: Bearer synthetic-access\r\n" +
			"chatgpt-account-id: account-1\r\n" +
			"originator: codex_cli_rs\r\n" +
			"user-agent: " + agent + "\r\n" +
			"accept: */*\r\n" +
			"accept-encoding: zstd,gzip\r\n" +
			"host: chatgpt.com\r\n\r\n",
		"GET /backend-api/wham/usage HTTP/1.1\r\n" +
			"user-agent: " + agent + "\r\n" +
			"authorization: Bearer synthetic-access\r\n" +
			"chatgpt-account-id: account-1\r\n" +
			"accept: */*\r\n" +
			"accept-encoding: zstd,gzip\r\n" +
			"host: chatgpt.com\r\n\r\n",
		"POST /oauth/token HTTP/1.1\r\n" +
			"content-type: application/json\r\n" +
			"originator: codex_cli_rs\r\n" +
			"user-agent: " + agent + "\r\n" +
			"accept: */*\r\n" +
			"accept-encoding: zstd,gzip\r\n" +
			"host: auth.openai.com\r\n" +
			"content-length: " + strconv.Itoa(len(refresh)) + "\r\n\r\n",
	}
	if !slices.Equal(upstream.heads, want) {
		t.Fatalf("requests were written as\n%q\nwant\n%q", upstream.heads, want)
	}
	if body := upstream.bodies[2]; body != refresh {
		t.Fatalf("refresh body %q", body)
	}
	// One connection for each request, none offering a protocol: offered h2
	// or http/1.1, the handshake would no longer be the one Codex makes.
	if len(upstream.offered) != 3 || len(upstream.offered[0])+len(upstream.offered[1])+len(upstream.offered[2]) != 0 {
		t.Fatalf("handshakes offered %q, want no protocol on each of three", upstream.offered)
	}
}

// A header the caller did not order still leaves, after the ordered ones and
// ahead of what the client adds, and one the client would add is not written
// twice. A value that would end the header early is refused before anything
// is sent.
func TestCodexRequestHead(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://chatgpt.com/x?y=1", nil)
	req.Header.Set("X-Later", "2")
	req.Header.Set("Accept", "application/json")
	req = codexHead(req, "user-agent", "codex_cli_rs/0.174.0", "authorization", "Bearer a")
	head, err := codexRequestHead(req, true, 3)
	want := "POST /x?y=1 HTTP/1.1\r\nuser-agent: codex_cli_rs/0.174.0\r\nauthorization: Bearer a\r\naccept: application/json\r\nx-later: 2\r\naccept-encoding: zstd,gzip\r\nhost: chatgpt.com\r\ncontent-length: 3\r\n\r\n"
	if err != nil || string(head) != want {
		t.Fatalf("head %q, %v\nwant %q", head, err, want)
	}
	req = codexHead(req, "version", "0.174.0\r\nx-injected: 1")
	if head, err := codexRequestHead(req, false, 0); err == nil {
		t.Fatalf("a value with a line break was written: %q", head)
	}
}

// With connect_proxy the requests leave through it by CONNECT, and what is
// written inside the tunnel is the same head.
func TestCodexRequestsLeaveThroughConnectProxy(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	upstream := newCodexUpstream(t, map[string]string{
		"/backend-api/wham/usage": "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 20\r\n\r\n" + `{"plan_type":"plus"}`,
	})
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	asked := make(chan string, 1)
	go func() {
		conn, err := proxy.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		asked <- req.Method + " " + req.RequestURI
		target, err := net.Dial("tcp", upstream.listener.Addr().String())
		if err != nil {
			return
		}
		defer target.Close()
		io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
		go io.Copy(target, reader)
		io.Copy(conn, target)
	}()

	transport := codexCLITransport(proxy.Addr().String()).(*codexWireTransport)
	transport.tls = &tls.Config{RootCAs: upstream.roots, ServerName: "example.com"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var credential codexCredential
	credential.Secret.Token, credential.AccountID = "synthetic-access", "account-1"
	var used struct {
		Plan string `json:"plan_type"`
	}
	if failure, _, _ := (capabilitySource{transport: transport, version: "0.174.0"}).query(ctx, credential, "/backend-api/wham/usage", &used); failure != "" || used.Plan != "plus" {
		t.Fatalf("usage: %+v, %q", used, failure)
	}
	if got := <-asked; got != "CONNECT chatgpt.com:443" {
		t.Fatalf("the proxy was asked %q", got)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.heads) != 1 || !strings.HasPrefix(upstream.heads[0], "GET /backend-api/wham/usage HTTP/1.1\r\nuser-agent: ") || !strings.HasSuffix(upstream.heads[0], "host: chatgpt.com\r\n\r\n") {
		t.Fatalf("inside the tunnel: %q", upstream.heads)
	}
}

// A proxy named without a port is reached on its scheme's own, as net/http
// reaches it: 1080 for SOCKS5, 80 and 443 for HTTP and HTTPS.
func TestCodexProxyWithoutPortTakesItsSchemesOwn(t *testing.T) {
	refused := errors.New("refused")
	for proxy, want := range map[string]string{
		"socks5://proxy.test":      "proxy.test:1080",
		"socks5h://proxy.test":     "proxy.test:1080",
		"socks5://[::1]":           "[::1]:1080",
		"socks5://proxy.test:9050": "proxy.test:9050",
		"http://proxy.test":        "proxy.test:80",
		"https://proxy.test":       "proxy.test:443",
		"http://proxy.test:3128":   "proxy.test:3128",
	} {
		via, err := url.Parse(proxy)
		if err != nil {
			t.Fatal(err)
		}
		var dialed []string
		_, err = codexDial(context.Background(), func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return nil, refused
		}, via, "chatgpt.com:443")
		if !errors.Is(err, refused) || !slices.Equal(dialed, []string{want}) {
			t.Errorf("%s: dialed %q and ended with %v, want %s", proxy, dialed, err, want)
		}
	}
}

// A SOCKS5 proxy named without a port carries the request: the proxy is
// asked for the upstream by name, and the request inside is Codex's.
func TestCodexRequestsLeaveThroughSOCKS5ProxyWithoutPort(t *testing.T) {
	upstream := newCodexUpstream(t, map[string]string{
		"/backend-api/wham/usage": "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 20\r\n\r\n" + `{"plan_type":"plus"}`,
	})
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	asked := make(chan string, 1)
	go func() {
		conn, err := proxy.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Version 5 offering one method, no authentication.
		greeting := make([]byte, 3)
		if _, err := io.ReadFull(conn, greeting); err != nil || !bytes.Equal(greeting, []byte{5, 1, 0}) {
			return
		}
		conn.Write([]byte{5, 0})
		// Version 5, connect, reserved, a domain name, its length.
		request := make([]byte, 5)
		if _, err := io.ReadFull(conn, request); err != nil || !bytes.Equal(request[:4], []byte{5, 1, 0, 3}) {
			return
		}
		name := make([]byte, int(request[4])+2)
		if _, err := io.ReadFull(conn, name); err != nil {
			return
		}
		port := name[len(name)-2:]
		asked <- fmt.Sprintf("%s:%d", name[:len(name)-2], int(port[0])<<8|int(port[1]))
		target, err := net.Dial("tcp", upstream.listener.Addr().String())
		if err != nil {
			return
		}
		defer target.Close()
		conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		go io.Copy(target, conn)
		io.Copy(conn, target)
	}()

	var dialed []string
	transport := &codexWireTransport{
		tls:   &tls.Config{RootCAs: upstream.roots, ServerName: "example.com"},
		proxy: func(*url.URL) (*url.URL, error) { return url.Parse("socks5://proxy.test") },
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			return (&net.Dialer{}).DialContext(ctx, network, proxy.Addr().String())
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var credential codexCredential
	credential.Secret.Token, credential.AccountID = "synthetic-access", "account-1"
	var used struct {
		Plan string `json:"plan_type"`
	}
	if failure, _, _ := (capabilitySource{transport: transport, version: "0.174.0"}).query(ctx, credential, "/backend-api/wham/usage", &used); failure != "" || used.Plan != "plus" {
		t.Fatalf("usage: %+v, %q", used, failure)
	}
	if !slices.Equal(dialed, []string{"proxy.test:1080"}) {
		t.Fatalf("dialed %q, want the proxy on 1080", dialed)
	}
	if got := <-asked; got != "chatgpt.com:443" {
		t.Fatalf("the proxy was asked for %q", got)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.heads) != 1 || !strings.HasPrefix(upstream.heads[0], "GET /backend-api/wham/usage HTTP/1.1\r\nuser-agent: ") || !strings.HasSuffix(upstream.heads[0], "host: chatgpt.com\r\n\r\n") {
		t.Fatalf("inside the tunnel: %q", upstream.heads)
	}
}

// A request ends with its context, while it waits for an answer and while
// its body is still arriving, and reports the context's own error.
func TestCodexRequestEndsWithItsContext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				req, err := http.ReadRequest(reader)
				if err != nil {
					return
				}
				if req.URL.Path == "/partial" {
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\npart")
				}
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	transport := &codexWireTransport{}
	for _, path := range []string{"/silent", "/partial"} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+listener.Addr().String()+path, nil)
		started := time.Now()
		res, err := transport.RoundTrip(req)
		if err == nil {
			_, err = io.ReadAll(res.Body)
			res.Body.Close()
		}
		cancel()
		if err == nil || time.Since(started) > 5*time.Second {
			t.Fatalf("%s: ended with %v after %s", path, err, time.Since(started))
		}
		if path == "/silent" && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: ended with %v, want the context's error", path, err)
		}
	}
}

// A Bee leaves for OpenAI as Codex does whether or not it names a
// connect_proxy: with one, while it runs, through that proxy; without one,
// directly. A transport the caller brings, or a default transport a test put
// in place, is used as it is.
func TestEveryCodexTransportSpeaksAsTheCLI(t *testing.T) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
	path := writeEgress(t, `{"targets": ["chatgpt.com:443"], "connect_proxy": "http://127.0.0.1:8080", "codex": {"home": "/x", "store": "file"}, "capabilities": {}}`, 0600)
	cfg, err := readEgress(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	usage, _ := http.NewRequest("GET", "https://chatgpt.com/backend-api/wham/usage", nil)
	for name, transport := range map[string]http.RoundTripper{"credential source": cfg.Codex.transport, "capability source": cfg.Capabilities.transport} {
		wire, ok := transport.(*codexWireTransport)
		if !ok {
			t.Errorf("%s: OpenAI requests would not leave as Codex writes them, but on %T", name, transport)
			continue
		}
		if proxy, err := wire.proxy(usage.URL); err != nil || proxy == nil || proxy.Host != "127.0.0.1:8080" {
			t.Errorf("%s: OpenAI requests leave through %v, %v, want connect_proxy", name, proxy, err)
		}
	}
	direct, ok := codexTransport(nil).(*codexWireTransport)
	if !ok {
		t.Fatal("without connect_proxy, OpenAI requests would leave on the default transport")
	}
	if proxy, err := direct.proxy(usage.URL); err != nil || proxy != nil {
		t.Errorf("without connect_proxy, OpenAI requests leave through %v, %v", proxy, err)
	}
	own := &http.Transport{}
	if codexTransport(own) != http.RoundTripper(own) {
		t.Error("a caller's transport was replaced")
	}
	standard := http.DefaultTransport
	defer func() { http.DefaultTransport = standard }()
	http.DefaultTransport = failingTransport{}
	if codexTransport(nil) != nil {
		t.Error("a default transport a test put in place would not receive the requests")
	}
}

// Opening a connection has a limit of its own, well inside a request's
// deadline, which is sized for a slow body: a proxy that accepts and never
// answers, or a host that never shakes hands, fails the request then.
func TestCodexConnectionSetupHasItsOwnLimit(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	go func() {
		for {
			conn, err := silent.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	toSilent := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, silent.Addr().String())
	}
	for name, transport := range map[string]*codexWireTransport{
		"a proxy that never answers CONNECT": {setup: 200 * time.Millisecond, proxy: func(*url.URL) (*url.URL, error) {
			return &url.URL{Scheme: "http", Host: silent.Addr().String()}, nil
		}},
		"a host that never shakes hands": {setup: 200 * time.Millisecond, dial: toSilent},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, "GET", "https://chatgpt.com/backend-api/wham/usage", nil)
		started := time.Now()
		res, err := transport.RoundTrip(req)
		if err == nil {
			res.Body.Close()
		}
		elapsed := time.Since(started)
		cancel()
		if err == nil || elapsed > 5*time.Second || !strings.Contains(err.Error(), "connecting to chatgpt.com:443 took longer than 200ms") {
			t.Errorf("%s: ended with %v after %s, want the setup limit", name, err, elapsed)
		}
	}
}

// Closing a body gives up the connection at once, whatever the upstream
// still owes: an answer in zstd whose sender stalls does not hold Close until
// the request's deadline.
func TestCodexBodyClosesWithoutWaitingForTheRest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if _, err := http.ReadRequest(reader); err != nil {
			return
		}
		// One complete frame, and no end to the body.
		frame := zstded(t, "hello")
		fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Encoding: zstd\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(frame), frame)
		io.Copy(io.Discard, conn)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+listener.Addr().String()+"/", nil)
	res, err := (&codexWireTransport{}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	read := make([]byte, 5)
	if _, err := io.ReadFull(res.Body, read); err != nil || string(read) != "hello" {
		t.Fatalf("read %q, %v", read, err)
	}
	started := time.Now()
	res.Body.Close()
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("closing the body took %s", elapsed)
	}
}

// A refresh names why it was asked for, as Codex does: a token within five
// minutes of expiry, or already expired, is refreshed ahead of time; any
// other refresh Hive asks for follows a rejected or outdated token.
func TestCodexRefreshReasonFollowsCodex(t *testing.T) {
	now := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	for expiresAt, want := range map[time.Time]string{
		{}:                           "proactive_expiry",
		now.Add(-time.Hour):          "proactive_expiry",
		now.Add(5 * time.Minute):     "proactive_expiry",
		now.Add(5*time.Minute + 1):   "unauthorized_recovery",
		now.Add(10 * 24 * time.Hour): "unauthorized_recovery",
	} {
		if got := codexRefreshReason(expiresAt, now); got != want {
			t.Errorf("expiry %s: reason %q, want %q", expiresAt, got, want)
		}
	}
}
