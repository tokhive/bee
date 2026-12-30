package bee

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// officialTransport carries Bee's own HTTPS to the official hosts — capability
// queries, OAuth refresh and the Claude profile — through connect_proxy when
// the process has no HTTPS_PROXY, so one proxy setting covers both the TEE
// tunnel and these requests. An HTTPS_PROXY that is set keeps its meaning,
// NO_PROXY included, and loopback hosts are never proxied. Requests to Hive
// use it only when the desktop app's network setting says so (useHiveProxy).
func officialTransport(connectProxy string) http.RoundTripper {
	proxy, _ := officialProxyPolicy(connectProxy)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		return proxy(req.URL)
	}
	return transport
}

// antigravityCLITransport carries Bee's own requests to Google — account
// calls, the token endpoint and userinfo — the way the Antigravity CLI's
// client carries them: over HTTP/1.1, offering nothing else in its TLS
// handshake. Bee sends these with the CLI's User-Agent, and the CLI never
// speaks HTTP/2 to those hosts. agy 1.5.26 offered, on 2026-12-08, the ALPN
// protocol http/1.1 alone to cloudcode-pa, daily-cloudcode-pa and
// www.googleapis.com, and wrote every request to them as HTTP/1.1. The proxy
// is officialTransport's.
//
// net/http writes an HTTP/1.1 head as the CLI does (Host, User-Agent,
// Content-Length, the other headers by name, Accept-Encoding: gzip), and names
// itself Go-http-client/1.1 where a request sets no User-Agent, as the CLI's
// userinfo request does.
func antigravityCLITransport(connectProxy string) http.RoundTripper {
	transport := officialTransport(connectProxy).(*http.Transport)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport.Protocols = protocols
	// The clone took the default transport's TLS configuration, which offers
	// h2 first; what is offered has to change with the protocols spoken.
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	return transport
}

// antigravityDirectTransport is antigravityCLITransport for a Bee with no
// connect_proxy, made once so its connections are kept between calls.
var antigravityDirectTransport = sync.OnceValue(func() http.RoundTripper { return antigravityCLITransport("") })

// deviceConnectProxy is the connect_proxy address the egress configuration
// beside a device configuration names, or "" when it names none. A command
// that is not bee run reads it to leave through the same proxy as bee run.
func deviceConnectProxy(ctx context.Context, directory string) string {
	// Only the proxy is wanted: a key file that cannot be read does not
	// hide it.
	if cfg, err := readEgressKeysLater(filepath.Join(directory, "egress.json")); err == nil && cfg.ConnectProxy != "" {
		if address, err := localConnectProxy(cfg.ConnectProxy); err == nil {
			return address
		}
	}
	return ""
}

func officialProxyPolicy(connectProxy string) (func(*url.URL) (*url.URL, error), bool) {
	// Capture this revision's environment instead of ProxyFromEnvironment's
	// process-wide cache. NO_PROXY applies equally to the dedicated fallback.
	policy := httpproxy.FromEnvironment()
	environment := policy.HTTPSProxy != ""
	if policy.HTTPSProxy == "" && connectProxy != "" {
		policy.HTTPSProxy = "http://" + connectProxy
	}
	return policy.ProxyFunc(), environment
}

func localConnectProxy(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err == nil && u.Scheme == "http" && u.User == nil && u.Opaque == "" && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" {
		ip := net.ParseIP(u.Hostname())
		port, err := strconv.Atoi(u.Port())
		if ip != nil && ip.IsLoopback() && err == nil && port > 0 && port <= 65535 {
			return u.Host, nil
		}
	}
	return "", errors.New("connect_proxy must be an unauthenticated HTTP proxy at an explicit loopback IP address and port")
}

// Preserve classification without exposing proxy/network details in public errors.
type proxyError struct {
	message string
	cause   error
}

func (e proxyError) Error() string {
	if e.cause != nil {
		return e.message + ": " + e.cause.Error()
	}
	return e.message
}
func (e proxyError) Unwrap() error { return e.cause }

type bufferedProxyConn struct {
	net.Conn
	reader io.Reader
}

func (c *bufferedProxyConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// ProxyConnectTimeout bounds how long Bee waits for a CONNECT reply from the
// local egress proxy. Tests shorten it so they do not wait out the production
// timeout.
var ProxyConnectTimeout = 10 * time.Second

// CONNECT carries the existing TEE TLS stream; Bee never terminates upstream TLS.
func (cfg *egressConfig) dialEgress(ctx context.Context, target string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	if cfg.ConnectProxy == "" {
		done := beeEgressPhase(ctx, "direct_dial")
		conn, err := dialer.DialContext(ctx, "tcp", target)
		done(err)
		return conn, err
	}
	address, err := localConnectProxy(cfg.ConnectProxy)
	if err != nil {
		return nil, err
	}
	dialDone := beeEgressPhase(ctx, "proxy_dial")
	conn, err := dialer.DialContext(ctx, "tcp", address)
	dialDone(err)
	if err != nil {
		return nil, proxyError{"failed to connect to local egress proxy", err}
	}
	connectDone := beeEgressPhase(ctx, "proxy_connect")
	ok := false
	defer func() {
		if !ok {
			connectDone(errors.New("proxy connection failed"))
			conn.Close()
		}
	}()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(ProxyConnectTimeout))
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: make(http.Header)}
	if err := req.Write(conn); err != nil {
		return nil, proxyError{"egress proxy handshake failed", err}
	}
	reader := bufio.NewReader(io.LimitReader(conn, 32<<10))
	response, err := http.ReadResponse(reader, req)
	if err != nil {
		return nil, proxyError{"egress proxy did not establish a tunnel", err}
	}
	if response.StatusCode != http.StatusOK {
		return nil, proxyError{fmt.Sprintf("egress proxy CONNECT returned HTTP status=%d; required=200", response.StatusCode), nil}
	}
	// Preserve any bytes read past the bounded CONNECT headers before lifting the limit.
	pending, _ := reader.Peek(reader.Buffered())
	prefix := bytes.Clone(pending)
	if !stop() || ctx.Err() != nil {
		return nil, errors.New("egress proxy handshake cancelled")
	}
	if err = conn.SetDeadline(time.Time{}); err != nil {
		return nil, proxyError{"egress proxy connection closed", err}
	}
	ok = true
	connectDone(nil)
	return &bufferedProxyConn{Conn: conn, reader: io.MultiReader(bytes.NewReader(prefix), conn)}, nil
}
