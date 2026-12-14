package bee

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/http/httpguts"
	netproxy "golang.org/x/net/proxy"
)

// codexWireTransport carries Bee's own requests to OpenAI — the models
// catalog, the account's usage and the token refresh — the way Codex's HTTP
// client carries them. Bee sends these with Codex's User-Agent, and Codex
// speaks HTTP/1.1 to those hosts, offers no ALPN protocol in its TLS
// handshake, and writes a request head no Go client writes: every name in
// lower case, in the order the request was built, then accept,
// accept-encoding, host and, with a body, content-length. Codex 0.174.0
// wrote, on 2026-12-08, with nothing between these lines and no others:
//
//	GET /backend-api/codex/models?client_version=0.174.0 HTTP/1.1
//	version: 0.174.0
//	authorization: Bearer …
//	chatgpt-account-id: …
//	originator: codex_exec
//	user-agent: codex_exec/0.174.0 (Mac OS 27.2.1; arm64) unknown (codex_exec; 0.174.0)
//	accept: */*
//	accept-encoding: zstd,gzip
//	host: chatgpt.com
//
//	GET /backend-api/wham/usage HTTP/1.1
//	user-agent: …
//	authorization: Bearer …
//	chatgpt-account-id: …
//	accept: */*
//	accept-encoding: zstd,gzip
//	host: chatgpt.com
//
// net/http writes neither. Over HTTP/1.1 it puts Host first, capitalizes
// every name and sorts the rest; over HTTP/2, which these requests used
// before, the names are lower-case but the protocol is one Codex does not
// speak to these hosts.
//
// A connection carries one request and closes with its response body: these
// requests are minutes apart, longer than Codex's own client keeps an idle
// connection.
type codexWireTransport struct {
	// proxy names the proxy a request leaves through, as officialTransport's
	// does.
	proxy func(*url.URL) (*url.URL, error)
	// tls is the TLS configuration to start from, and dial what opens a TCP
	// connection; both nil outside tests.
	tls  *tls.Config
	dial codexDialer
	// setup is how long opening a connection may take; zero outside tests,
	// which stands for codexConnectTimeout.
	setup time.Duration
}

// codexConnectTimeout bounds opening a connection: the dial, a proxy's
// CONNECT or SOCKS5 exchange, and each TLS handshake. A request's own
// deadline is sized for a slow response body, minutes for the models
// catalog, so a proxy or a handshake that stalls has to fail long before it.
const codexConnectTimeout = 30 * time.Second

// codexDialer opens a TCP connection.
type codexDialer func(ctx context.Context, network, address string) (net.Conn, error)

func (d codexDialer) Dial(network, address string) (net.Conn, error) {
	return d(context.Background(), network, address)
}

func (d codexDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d(ctx, network, address)
}

// codexCLITransport is the codexWireTransport of a Bee whose egress
// configuration names connectProxy, or none. The proxy is officialTransport's:
// an HTTPS_PROXY that is set keeps its meaning, and connect_proxy stands in
// when there is none.
func codexCLITransport(connectProxy string) http.RoundTripper {
	proxy, _ := officialProxyPolicy(connectProxy)
	return &codexWireTransport{proxy: proxy}
}

// codexTransport is what a request of Bee's own to OpenAI leaves on: the
// transport its source was given, or else the one of a Bee with no
// connect_proxy. A test that replaces http.DefaultTransport still receives
// the requests of a source given none.
func codexTransport(transport http.RoundTripper) http.RoundTripper {
	if _, standard := http.DefaultTransport.(*http.Transport); transport == nil && standard {
		return codexCLITransport("")
	}
	return transport
}

// codexHeadKey is the context key a request's header order travels under.
type codexHeadKey struct{}

// codexHead sets a request's headers, given as a name and its value in turn,
// and records their order for codexWireTransport, which writes them in it.
// Any other transport sends them as it sends every header.
func codexHead(req *http.Request, fields ...string) *http.Request {
	order := make([]string, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		req.Header.Set(fields[i], fields[i+1])
		order = append(order, fields[i])
	}
	return req.WithContext(context.WithValue(req.Context(), codexHeadKey{}, order))
}

// codexRequestHead is a request's head as Codex's HTTP client writes it: the
// headers codexHead ordered, any other the request carries by name, then
// what that client adds itself. length is the body's, written only for a
// request that has one.
func codexRequestHead(req *http.Request, hasBody bool, length int) ([]byte, error) {
	var head bytes.Buffer
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\n", req.Method, req.URL.RequestURI())
	written := map[string]bool{}
	write := func(name string, values ...string) error {
		name = strings.ToLower(name)
		if written[name] {
			return nil
		}
		written[name] = true
		for _, value := range values {
			if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
				return fmt.Errorf("request header %q cannot be sent", name)
			}
			head.WriteString(name + ": " + value + "\r\n")
		}
		return nil
	}
	order, _ := req.Context().Value(codexHeadKey{}).([]string)
	others := make([]string, 0, len(req.Header))
	for name := range req.Header {
		others = append(others, name)
	}
	slices.Sort(others)
	for _, name := range append(slices.Clone(order), others...) {
		if err := write(name, req.Header.Values(name)...); err != nil {
			return nil, err
		}
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	for _, added := range [][2]string{{"accept", "*/*"}, {"accept-encoding", "zstd,gzip"}, {"host", host}} {
		if err := write(added[0], added[1]); err != nil {
			return nil, err
		}
	}
	if hasBody {
		head.WriteString("content-length: " + strconv.Itoa(length) + "\r\n")
	}
	head.WriteString("\r\n")
	return head.Bytes(), nil
}

func (t *codexWireTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	var body []byte
	hasBody := req.Body != nil && req.Body != http.NoBody
	if hasBody {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	head, err := codexRequestHead(req, hasBody, len(body))
	if err != nil {
		return nil, err
	}
	conn, err := t.connect(ctx, req.URL)
	if err != nil {
		return nil, codexWireFailure(ctx, err)
	}
	// The caller's deadline bounds the response body too, so the connection
	// stays tied to the context until the body is closed.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	release := func() {
		stop()
		conn.Close()
	}
	if _, err := conn.Write(append(head, body...)); err != nil {
		release()
		return nil, codexWireFailure(ctx, err)
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, req)
	// An informational response precedes the one that answers the request.
	for err == nil && res.StatusCode >= 100 && res.StatusCode < 200 && res.StatusCode != http.StatusSwitchingProtocols {
		res, err = http.ReadResponse(reader, req)
	}
	if err != nil {
		release()
		return nil, codexWireFailure(ctx, err)
	}
	coding := strings.ToLower(strings.TrimSpace(res.Header.Get("Content-Encoding")))
	if coding == "gzip" || coding == "zstd" {
		res.Header.Del("Content-Encoding")
		res.Header.Del("Content-Length")
		res.ContentLength, res.Uncompressed = -1, true
	}
	res.Body = &codexWireBody{raw: res.Body, coding: coding, release: release}
	return res, nil
}

// codexWireFailure is the context's own error once it has ended, which closed
// the connection, and otherwise the failure as it is.
func codexWireFailure(ctx context.Context, err error) error {
	if ended := ctx.Err(); ended != nil {
		return ended
	}
	return err
}

// codexWireBody is a response body. It decodes the content coding the
// request asked for and, closed, gives up the connection.
type codexWireBody struct {
	raw     io.ReadCloser
	coding  string
	decoded io.Reader
	zstd    *zstd.Decoder
	release func()
}

func (b *codexWireBody) Read(p []byte) (int, error) {
	if b.decoded == nil {
		switch b.coding {
		case "gzip":
			reader, err := gzip.NewReader(b.raw)
			if err != nil {
				return 0, err
			}
			b.decoded = reader
		case "zstd":
			decoder, err := zstd.NewReader(b.raw)
			if err != nil {
				return 0, err
			}
			b.zstd, b.decoded = decoder, decoder
		default:
			b.decoded = b.raw
		}
	}
	return b.decoded.Read(p)
}

func (b *codexWireBody) Close() error {
	// The connection goes first: on a live one, closing the decoder would
	// wait for its reader, and closing the body would read whatever of the
	// response is left.
	b.release()
	if b.zstd != nil {
		b.zstd.Close()
	}
	b.raw.Close()
	return nil
}

// connect opens the connection a request to target is written on: to the
// host, through the proxy the policy names for it, and under TLS for https.
// The handshake offers no ALPN protocol, as Codex's does not.
func (t *codexWireTransport) connect(ctx context.Context, target *url.URL) (net.Conn, error) {
	ports := map[string]string{"https": "443", "http": "80"}
	if ports[target.Scheme] == "" || target.Hostname() == "" {
		return nil, fmt.Errorf("unsupported request URL scheme %q", target.Scheme)
	}
	address := target.Host
	if target.Port() == "" {
		address = net.JoinHostPort(target.Hostname(), ports[target.Scheme])
	}
	var via *url.URL
	if t.proxy != nil {
		var err error
		if via, err = t.proxy(target); err != nil {
			return nil, err
		}
	}
	dial := t.dial
	if dial == nil {
		dial = (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext
	}
	limit := t.setup
	if limit == 0 {
		limit = codexConnectTimeout
	}
	// Ending this context once the connection stands does not touch it: every
	// step below watches the context only while it runs.
	setup, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	conn, err := codexDial(setup, dial, via, address)
	if err == nil && target.Scheme == "https" {
		config := &tls.Config{}
		if t.tls != nil {
			config = t.tls.Clone()
		}
		if config.ServerName == "" {
			config.ServerName = target.Hostname()
		}
		config.NextProtos = nil
		secure := tls.Client(conn, config)
		if err = secure.HandshakeContext(setup); err != nil {
			conn.Close()
		}
		conn = secure
	}
	if err != nil {
		if setup.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("connecting to %s took longer than %s: %w", address, limit, err)
		}
		return nil, err
	}
	return conn, nil
}

// codexDial connects to address, directly or through via: an HTTP or HTTPS
// proxy by CONNECT, a SOCKS5 proxy by its own handshake. Those are the
// proxies net/http takes from the same policy.
func codexDial(ctx context.Context, dial codexDialer, via *url.URL, address string) (net.Conn, error) {
	if via == nil {
		return dial(ctx, "tcp", address)
	}
	// A proxy URL without a port means its scheme's own, as it does to net/http.
	port := map[string]string{"http": "80", "https": "443", "socks5": "1080", "socks5h": "1080"}[via.Scheme]
	if port == "" {
		return nil, proxyError{fmt.Sprintf("unsupported proxy scheme %q", via.Scheme), nil}
	}
	proxyAddress := via.Host
	if via.Port() == "" {
		proxyAddress = net.JoinHostPort(via.Hostname(), port)
	}
	if via.Scheme == "socks5" || via.Scheme == "socks5h" {
		var auth *netproxy.Auth
		if via.User != nil {
			password, _ := via.User.Password()
			auth = &netproxy.Auth{User: via.User.Username(), Password: password}
		}
		socks, err := netproxy.SOCKS5("tcp", proxyAddress, auth, dial)
		if err != nil {
			return nil, proxyError{"failed to set up the proxy", err}
		}
		conn, err := socks.(netproxy.ContextDialer).DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, proxyError{"proxy did not connect", err}
		}
		return conn, nil
	}
	conn, err := dial(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, proxyError{"failed to connect to the proxy", err}
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if via.Scheme == "https" {
		secure := tls.Client(conn, &tls.Config{ServerName: via.Hostname()})
		if err := secure.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, proxyError{"proxy TLS handshake failed", err}
		}
		conn = secure
	}
	connect := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: address}, Host: address, Header: make(http.Header)}
	if via.User != nil {
		password, _ := via.User.Password()
		connect.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(via.User.Username()+":"+password)))
	}
	if err := connect.Write(conn); err != nil {
		conn.Close()
		return nil, proxyError{"proxy handshake failed", err}
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, connect)
	if err != nil {
		conn.Close()
		return nil, proxyError{"proxy did not establish a tunnel", err}
	}
	if res.StatusCode != http.StatusOK {
		conn.Close()
		return nil, proxyError{fmt.Sprintf("proxy CONNECT returned HTTP status=%d; required=200", res.StatusCode), nil}
	}
	if !stop() || ctx.Err() != nil {
		conn.Close()
		return nil, errors.New("proxy handshake cancelled")
	}
	// Keep what was read past the proxy's answer.
	pending, _ := reader.Peek(reader.Buffered())
	if len(pending) == 0 {
		return conn, nil
	}
	return &bufferedProxyConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(bytes.Clone(pending)), conn)}, nil
}
