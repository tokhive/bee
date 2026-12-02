package workspace

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// A harness sandbox has no network. Its model traffic reaches the provider
// through a per-session unix socket this file serves: the bridge inside the
// sandbox listens on loopback and forwards here, and each HTTP request is
// carried to Hive over one tunnel stream opened by the agent.
//
// The proxy is the trust boundary on the Provider's side. The sandbox is root
// inside its own namespace and can send anything, so only the inference methods
// and paths the official harnesses use are accepted, bodies are bounded, and a
// sandbox cannot open unbounded concurrent requests.

const (
	inferenceSocketName = "inference.sock"
	// inferenceBodyLimit matches Hive's own request ceiling. A larger body is
	// refused here rather than spending the tunnel on bytes Hive will drop.
	inferenceBodyLimit = 32 << 20
	// inferenceConcurrency bounds requests one sandbox may have in flight.
	// The official harnesses keep one request at a time; a small allowance
	// covers a retry overlapping its predecessor.
	inferenceConcurrency = 4
	// inferenceHeaderGrace bounds how long a client may take to send request
	// headers. The body and response are not deadline-bound: a model turn can
	// take minutes.
	inferenceHeaderGrace = 30 * time.Second
	// inferencePathLimit keeps the socket path below the smallest unix-socket
	// path limit the supported platforms impose (104 bytes on macOS, 108 on
	// Linux). The workspace root can be arbitrarily deep, so the socket gets a
	// short directory of its own rather than living under it.
	inferencePathLimit = 100
)

// inferencePaths are the endpoints the official harnesses call. Everything
// else is refused before it reaches Hive.
var inferencePaths = map[string]bool{
	"/v1/responses":          true,
	"/anthropic/v1/messages": true,
}

// inferenceDialer opens one tunnel stream Hive serves for this workspace.
type inferenceDialer func(id string) (io.ReadWriteCloser, error)

// inferenceProxy serves one sandbox's model traffic. Close takes it down.
type inferenceProxy struct {
	id       string
	dir      string
	path     string
	dial     inferenceDialer
	listener net.Listener
	slots    chan struct{}

	mu      sync.Mutex
	closed  bool
	clients map[net.Conn]struct{}
}

// newInferenceProxy listens on a short socket path before the sandbox starts,
// so the socket exists when the directory is mounted into it.
func newInferenceProxy(id string, dial inferenceDialer) (*inferenceProxy, error) {
	dir, err := inferenceTempDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, inferenceSocketName)
	listener, err := net.Listen("unix", path)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	// The sandbox maps its root to the Bee's own uid, so this mode is what lets
	// it connect and nothing else on the host read the socket.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		_ = os.RemoveAll(dir)
		return nil, err
	}
	p := &inferenceProxy{
		id: id, dir: dir, path: path, dial: dial, listener: listener,
		slots:   make(chan struct{}, inferenceConcurrency),
		clients: map[net.Conn]struct{}{},
	}
	go p.serve()
	return p, nil
}

// inferenceTempDir returns a fresh directory whose socket path fits the
// platform's unix-socket limit. TMPDIR can be long, so /tmp is the fallback.
func inferenceTempDir() (string, error) {
	for _, base := range []string{os.TempDir(), "/tmp"} {
		if base == "" {
			continue
		}
		dir, err := os.MkdirTemp(base, "tokhive-inference-")
		if err != nil {
			continue
		}
		if len(filepath.Join(dir, inferenceSocketName)) <= inferencePathLimit {
			return dir, nil
		}
		_ = os.RemoveAll(dir)
	}
	return "", errors.New("workspace: no temporary directory short enough for the inference socket")
}

// Close stops accepting and ends the connections still open. The socket file
// is removed with the sandbox state directory.
func (p *inferenceProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	_ = p.listener.Close()
	for conn := range p.clients {
		_ = conn.Close()
	}
	p.mu.Unlock()
	_ = os.RemoveAll(p.dir)
}

func (p *inferenceProxy) serve() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		select {
		case p.slots <- struct{}{}:
		default:
			// The sandbox may open as many sockets as it likes; beyond the
			// bound it gets an answer instead of a goroutine and a stream.
			writeInferenceStatus(conn, http.StatusTooManyRequests)
			_ = conn.Close()
			continue
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			<-p.slots
			_ = conn.Close()
			return
		}
		p.clients[conn] = struct{}{}
		p.mu.Unlock()
		go func() {
			defer func() {
				p.mu.Lock()
				delete(p.clients, conn)
				p.mu.Unlock()
				<-p.slots
			}()
			p.serveConn(conn)
		}()
	}
}

// serveConn carries every request on one harness connection, in order. The
// harness keeps its connection open; each request is its own tunnel stream.
func (p *inferenceProxy) serveConn(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(inferenceHeaderGrace))
		req, err := http.ReadRequest(reader)
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Time{})
		if req.Method != http.MethodPost {
			writeInferenceStatus(conn, http.StatusMethodNotAllowed)
			return
		}
		if !inferencePaths[req.URL.Path] {
			writeInferenceStatus(conn, http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(io.LimitReader(req.Body, inferenceBodyLimit+1))
		_ = req.Body.Close()
		if err != nil {
			writeInferenceStatus(conn, http.StatusBadRequest)
			return
		}
		if len(body) > inferenceBodyLimit {
			writeInferenceStatus(conn, http.StatusRequestEntityTooLarge)
			return
		}
		closeAfter, err := p.forward(conn, req, body)
		if err != nil {
			writeInferenceStatus(conn, http.StatusBadGateway)
			return
		}
		if closeAfter || req.Close {
			return
		}
	}
}

// forward sends one request to Hive and streams the response back. The tunnel
// stream is one request's connection; Hive reads the HTTP request from it and
// writes the response, so the proxy relays bytes without interpreting them.
func (p *inferenceProxy) forward(conn net.Conn, req *http.Request, body []byte) (bool, error) {
	stream, err := p.dial(p.id)
	if err != nil {
		return false, err
	}
	defer stream.Close()
	if err := outboundRequest(req, body).Write(stream); err != nil {
		return false, err
	}
	resp, err := http.ReadResponse(bufio.NewReader(stream), req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if err := resp.Write(conn); err != nil {
		return false, err
	}
	return resp.Close, nil
}

// outboundRequest rebuilds the harness's request with the bounded body read
// from the sandbox. Hop-by-hop headers belong to the sandbox connection and
// must not be replayed onto the tunnel.
func outboundRequest(req *http.Request, body []byte) *http.Request {
	out := req.Clone(req.Context())
	out.Header = req.Header.Clone()
	for _, header := range []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Transfer-Encoding",
		"Upgrade", "Expect", "Te", "Trailer",
	} {
		out.Header.Del(header)
	}
	out.RequestURI = ""
	out.Close = false
	out.ContentLength = int64(len(body))
	if len(body) == 0 {
		out.Body = http.NoBody
	} else {
		out.Body = io.NopCloser(bytes.NewReader(body))
	}
	return out
}

// writeInferenceStatus answers a request the proxy refused without opening a
// tunnel stream. The body is empty; the harness sees a plain HTTP error.
func writeInferenceStatus(conn net.Conn, status int) {
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
		status, http.StatusText(status))
}
