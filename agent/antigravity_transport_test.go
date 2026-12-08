package bee

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// speaksAsAntigravityCLI reports whether a transport is set to reach Google
// the way the Antigravity CLI does: HTTP/1.1 and no other protocol, in what
// it speaks and in what its TLS handshake offers.
func speaksAsAntigravityCLI(transport http.RoundTripper) bool {
	t, ok := transport.(*http.Transport)
	return ok && t.Protocols != nil && t.Protocols.HTTP1() && !t.Protocols.HTTP2() && !t.Protocols.UnencryptedHTTP2() &&
		t.TLSClientConfig != nil && slices.Equal(t.TLSClientConfig.NextProtos, []string{"http/1.1"})
}

// Bee's requests to Google carry the Antigravity CLI's User-Agent, so they
// leave the way the CLI's do. agy 1.5.26 offered, on 2026-12-08, the ALPN
// protocol http/1.1 alone, and wrote, byte for byte,
//
//	POST /v1internal:loadCodeAssist HTTP/1.1
//	Host: daily-cloudcode-pa.googleapis.com
//	User-Agent: antigravity/cli/1.5.26 (...)
//	Content-Length: 38
//	Authorization: Bearer ...
//	Content-Type: application/json
//	Accept-Encoding: gzip
//
// and, to userinfo, a request under net/http's own name:
//
//	GET /oauth2/v2/userinfo HTTP/1.1
//	Host: www.googleapis.com
//	User-Agent: Go-http-client/1.1
//	Authorization: Bearer ...
//	Accept-Encoding: gzip
//
// The upstream here offers h2 first, as Google's does, so a client that
// offered it too would be answered in HTTP/2 and the heads would not read.
func TestAntigravityRequestsLeaveAsTheCLISendsThem(t *testing.T) {
	donor := httptest.NewTLSServer(nil)
	defer donor.Close()
	roots := x509.NewCertPool()
	roots.AddCert(donor.Certificate())

	var mu sync.Mutex
	var offered [][]string
	var heads []string
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: donor.TLS.Certificates,
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			mu.Lock()
			offered = append(offered, hello.SupportedProtos)
			mu.Unlock()
			return nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	answers := map[string]string{
		"/v1internal:loadCodeAssist": `{"cloudaicompanionProject":"aicode-consumers","currentTier":{"id":"free-tier"},"paidTier":{"id":"g1-pro-tier"}}`,
		"/oauth2/v2/userinfo":        `{"id":"100000000000000000001","email":"someone@example.com"}`,
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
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
						if value, ok := strings.CutPrefix(line, "Content-Length: "); ok {
							length, _ = strconv.Atoi(strings.TrimSpace(value))
						}
					}
					if _, err := io.CopyN(io.Discard, reader, int64(length)); err != nil {
						return
					}
					mu.Lock()
					heads = append(heads, head)
					mu.Unlock()
					answer := answers[strings.Fields(head)[1]]
					fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(answer), answer)
				}
			}()
		}
	}()

	// The requests name Google's hosts and are carried to the listener, whose
	// certificate is httptest's.
	transport := antigravityCLITransport("").(*http.Transport)
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
	}
	transport.TLSClientConfig.RootCAs = roots
	transport.TLSClientConfig.ServerName = "example.com"
	defer transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const token = "synthetic-access"
	account, err := antigravityLoad(token, antigravityOn(ctx, transport, antigravityBase(beewire.AntigravityDailyHost), token))
	if err != nil || account.project != "aicode-consumers" || account.plan != "pro" {
		t.Fatalf("loadCodeAssist: %+v, %v", account, err)
	}
	if id, _, err := antigravityUser(ctx, transport, token); err != nil || id != "100000000000000000001" {
		t.Fatalf("userinfo: %q, %v", id, err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"POST /v1internal:loadCodeAssist HTTP/1.1\r\n" +
			"Host: daily-cloudcode-pa.googleapis.com\r\n" +
			"User-Agent: " + beewire.AntigravityUserAgent(beewire.AntigravityClientVersion) + "\r\n" +
			"Content-Length: 38\r\n" +
			"Authorization: Bearer synthetic-access\r\n" +
			"Content-Type: application/json\r\n" +
			"Accept-Encoding: gzip\r\n\r\n",
		"GET /oauth2/v2/userinfo HTTP/1.1\r\n" +
			"Host: www.googleapis.com\r\n" +
			"User-Agent: Go-http-client/1.1\r\n" +
			"Authorization: Bearer synthetic-access\r\n" +
			"Accept-Encoding: gzip\r\n\r\n",
	}
	if !slices.Equal(heads, want) {
		t.Fatalf("requests were written as\n%q\nwant\n%q", heads, want)
	}
	// One connection for each host, and each offered HTTP/1.1 alone.
	if len(offered) != 2 || !slices.Equal(offered[0], []string{"http/1.1"}) || !slices.Equal(offered[1], []string{"http/1.1"}) {
		t.Fatalf("handshakes offered %q, want http/1.1 alone on each", offered)
	}
}

// A Bee leaves for Google as the CLI does whether or not it names a
// connect_proxy: with one, while it runs and for its account commands alike,
// through that proxy; without one, on one direct transport that keeps its
// connections. Bee's other official requests are not sent as Google's: the
// ones to OpenAI have Codex's own transport (see codex_wire_test.go), and the
// rest, the desktop app's OpenAI and Claude sign-ins among them, stay on the
// official transport.
func TestEveryAntigravityTransportSpeaksAsTheCLI(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	targets := `"targets": ["chatgpt.com:443", "api.anthropic.com:443", "cloudcode-pa.googleapis.com:443", "daily-cloudcode-pa.googleapis.com:443"]`
	path := writeEgress(t, `{`+targets+`, "connect_proxy": "http://127.0.0.1:8080", "codex": {"home": "/x", "store": "file"}, "claude": {"store": "keychain"}, "antigravity": {}}`, 0600)
	cfg, err := readEgress(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	google, _ := http.NewRequest("POST", "https://daily-cloudcode-pa.googleapis.com/v1internal:loadCodeAssist", nil)
	for name, transport := range map[string]http.RoundTripper{
		"bee run":         cfg.Antigravity.transport,
		"account command": antigravityTransport(context.Background(), filepath.Dir(path)),
	} {
		if !speaksAsAntigravityCLI(transport) {
			t.Errorf("%s: Google requests would not leave over HTTP/1.1 alone", name)
			continue
		}
		if proxy, err := transport.(*http.Transport).Proxy(google); err != nil || proxy == nil || proxy.Host != "127.0.0.1:8080" {
			t.Errorf("%s: Google requests leave through %v, %v, want connect_proxy", name, proxy, err)
		}
	}
	if cfg.Codex.transport == nil || cfg.Claude.transport == nil || speaksAsAntigravityCLI(cfg.Codex.transport) || speaksAsAntigravityCLI(cfg.Claude.transport) {
		t.Error("the other official requests would leave as Google's do")
	}
	// Nor is an OpenAI or Claude sign-in Google's: it leaves through the same
	// proxy on the official transport.
	openai, _ := http.NewRequest("POST", "https://auth.openai.com/oauth/token", nil)
	if signIn, ok := oauthSignInTransport(context.Background(), filepath.Dir(path)).(*http.Transport); !ok || speaksAsAntigravityCLI(signIn) {
		t.Error("an OpenAI or Claude sign-in would not leave on the official transport")
	} else if proxy, err := signIn.Proxy(openai); err != nil || proxy == nil || proxy.Host != "127.0.0.1:8080" {
		t.Errorf("an OpenAI or Claude sign-in leaves through %v, %v, want connect_proxy", proxy, err)
	}
	// Without connect_proxy neither names a transport of its own.
	bare := filepath.Dir(writeEgress(t, `{`+targets+`, "codex": {"home": "/x", "store": "file"}, "claude": {"store": "keychain"}, "antigravity": {}}`, 0600))
	if antigravityTransport(context.Background(), bare) != nil || oauthSignInTransport(context.Background(), bare) != nil {
		t.Error("a configuration without connect_proxy named a transport")
	}

	direct := antigravityHTTP(nil, time.Second).Transport
	if !speaksAsAntigravityCLI(direct) {
		t.Fatal("without connect_proxy, Google requests would leave on the default transport")
	}
	if antigravityHTTP(nil, time.Second).Transport != direct {
		t.Error("each direct request would open a connection of its own")
	}
	// A transport the caller brings is used as it is.
	own := &http.Transport{}
	if antigravityHTTP(own, time.Second).Transport != http.RoundTripper(own) {
		t.Error("a caller's transport was replaced")
	}
}
