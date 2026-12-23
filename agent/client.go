package bee

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/bee/relay"
)

type apiFailure struct {
	Status int
	Code   string
	Body   string
}

func (e *apiFailure) Error() string {
	detail := e.hint()
	text := fmt.Sprintf("Hive request rejected: HTTP %d; code=%q; required=HTTP 2xx", e.Status, safeText(e.Code))
	if e.Body != "" {
		text += "; response_body=" + e.Body
	}
	if detail != "" {
		text += "; " + detail
	}
	return text
}
func (e *apiFailure) hint() string {
	switch e.Code {
	case "device_exists":
		return "this user already has a Bee; review and confirm replacement in the web console"
	case "device_draining":
		return "waiting for the old Bee to finish execution and settlement"
	case "replacement_pending":
		return "a new Bee is already waiting for replacement"
	case "pairing_expired":
		return "pairing expired; run bee login again"
	case "pairing_redeemed":
		return "pairing already redeemed; verify device identity"
	case "invalid_device_credential":
		return "invalid device credential; verify the Hive address and local configuration"
	case "device_replaced":
		return "device replaced; the old device credential has been revoked"
	case "rate_limited":
		return "too many requests; try again later"
	}
	return ""
}

// DefaultHive is the Hive a new device pairs with when no address is given.
// Builds for another Hive override it: -ldflags "-X main.defaultHive=https://hive.example".
var DefaultHive = "https://console.tokhive.ai"

// hiveInput turns a typed Hive address into a URL, reading a bare host as HTTPS.
func hiveInput(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw != "" && !strings.Contains(raw, "://") {
		return "https://" + raw
	}
	return raw
}

func hiveOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("Hive address must be a valid HTTPS origin")
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || (u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback())) {
			return "", errors.New("HTTP is allowed only for loopback addresses; remote Hive must use HTTPS")
		}
	}
	return u.Scheme + "://" + u.Host, nil
}

// hiveTransport carries Bee's requests and its connection to Hive when the
// desktop app's network setting sends them through the local proxy; nil
// leaves them to the default transport, which follows HTTPS_PROXY alone.
var hiveTransport atomic.Pointer[http.Transport]

// useHiveProxy sends Bee's connections to Hive through the local proxy at
// address (host:port), or, with "", leaves them direct. An HTTPS_PROXY that
// is set keeps its meaning, and Hive on this machine is never proxied.
func useHiveProxy(address string) {
	if address == "" {
		hiveTransport.Store(nil)
		return
	}
	hiveTransport.Store(officialTransport(address).(*http.Transport))
}

func httpClient() *http.Client {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if transport := hiveTransport.Load(); transport != nil {
		client.Transport = transport
	}
	return client
}

func call(ctx context.Context, client *http.Client, origin, path, method, secret string, input, output any) error {
	return callLimit(ctx, client, origin, path, method, secret, 65536, input, output)
}

func callState(ctx context.Context, client *http.Client, state localState, path, method string, input, output any) error {
	return callStateLimit(ctx, client, state, path, method, 65536, input, output)
}

// callStateLimit is callState with a caller-chosen response ceiling. The
// credential-key statement is the one answer that can legitimately exceed the
// default: it carries the enclave's evidence inline.
func callStateLimit(ctx context.Context, client *http.Client, state localState, path, method string, limit int64, input, output any) error {
	return callLimit(ctx, client, state.Hive, path, method, state.Credential, limit, input, output)
}

func callLimit(ctx context.Context, client *http.Client, origin, path, method, secret string, limit int64, input, output any) (failure error) {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return &connectionRequestFailure{cause: fmt.Errorf("encode Hive request %s: %w", method, err), origin: origin, path: path, credential: secret}
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return &connectionRequestFailure{cause: fmt.Errorf("build Hive request %s: %w", method, err), origin: origin, path: path, credential: secret}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hive-Request", "1")
	req.Header.Set("User-Agent", userAgent())
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	started := time.Now()
	response, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return &connectionRequestFailure{cause: ctx.Err(), origin: origin, path: path, credential: secret}
		}
		return &connectionRequestFailure{cause: err, origin: origin, path: path, credential: secret}
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		data, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
		var result struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &result)
		failure := error(&apiFailure{Status: response.StatusCode, Code: result.Error.Code, Body: safeResponseBody(data, secret)})
		if readErr != nil {
			failure = errors.Join(failure, fmt.Errorf("read Hive error response: %w", readErr))
		}
		return &connectionRequestFailure{cause: failure, origin: origin, path: path, credential: secret}
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, limit))
	slog.Debug("Hive request", "module", "request", "method", method, "path", path, "status", response.StatusCode, "duration_ms", time.Since(started).Milliseconds())
	if output != nil {
		if err := decoder.Decode(output); err != nil {
			return &connectionRequestFailure{cause: fmt.Errorf("decode Hive response: %w", err), origin: origin, path: path, credential: secret}
		}
	}
	return nil
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func connect(ctx context.Context, state localState, egress *egressConfig, out io.Writer) error {
	if _, ok := out.(*console); !ok {
		// The console's handler serialises its own writes, and notify needs
		// to see it unwrapped to print records rather than bare lines.
		out = &synchronizedWriter{writer: out}
	}
	client := httpClient()
	client.Timeout = 0
	// A Bee with egress carries the tunnel; one without only keeps presence.
	path := "/api/bee/connect"
	if egress != nil {
		path = "/api/bee/agent"
	}
	endpoint := strings.Replace(strings.Replace(state.Hive, "https:", "wss:", 1), "http:", "ws:", 1) + path
	metrics := beeMetrics(ctx)
	defer metrics.disconnect()
	if egress != nil {
		if egress.review == nil {
			egress.review = newReviewWorker(ctx, reviewProxyOf(egress), runStatusFrom(ctx))
			egress.review.setClaudeCooldown(cooldownStoreIn(egress.stateDir))
		}
		egress.review.start(ctx, state)
	}
	attempted := false
	delay := time.Second
	conflicts := 0
	rejectionReported := false
	for {
		if ctx.Err() != nil {
			return nil
		}
		if attempted {
			metrics.reconnect()
		}
		attempted = true
		runStatusFrom(ctx).setConnection(connectionConnecting)
		connectStart := time.Now()
		handshake, cancel := context.WithTimeout(ctx, 10*time.Second)
		slog.Info("connecting to Hive", "module", "connect", "endpoint", endpoint, "delay_backoff", delay.String())
		status := runStatusFrom(ctx)
		var drain beewire.DrainState
		if status != nil {
			drain = status.drainReportState()
		}
		header := http.Header{"Authorization": []string{"Bearer " + state.Credential}, "User-Agent": []string{userAgent()}}
		if drain.Draining {
			header.Set(beewire.DrainHeader, "1")
		}
		if drain.Seq != 0 {
			header.Set(beewire.DrainSeqHeader, strconv.FormatUint(drain.Seq, 10))
		}
		if drain.Run != "" {
			header.Set(beewire.DrainRunHeader, drain.Run)
		}
		controls := beewire.ControlDrain
		if egress != nil {
			controls = beewire.ControlCapabilities + "," + controls
			// A Bee with no review CLI is not told of review tasks; one
			// installed later polls for them until the next connection.
			if egress.review != nil && egress.review.installed() {
				controls += "," + beewire.ControlAgentReview
			}
			if egress.residential != nil {
				controls += "," + beewire.ControlEgress
			}
		}
		header.Set(beewire.ControlsHeader, controls)
		status.drainController().handshakeStarted()
		conn, response, err := websocket.Dial(handshake, endpoint, &websocket.DialOptions{HTTPClient: client, HTTPHeader: header})
		cancel()
		metrics.connect(connectStart, err)
		handshakeConnected := err == nil
		if !handshakeConnected {
			status.drainController().handshakeFailed()
		}
		if handshakeConnected {
			if status != nil {
				status.drainConnected(drain)
			}
			delay, conflicts = time.Second, 0
			notifyConnected(out, endpoint)
			runStatusFrom(ctx).setConnection(connectionConnected)
			var live context.Context
			var end func()
			var syncFailures <-chan error
			var moved func() uint64
			if egress != nil {
				// The session ends a moment after ctx, not with it: a Bee
				// that is stopping tells Hive so first (leave), and only then
				// is the tunnel torn down. Ending both at once would close
				// the connection before the close frame could be written.
				sessionCtx, stopSession := context.WithCancel(context.WithoutCancel(beeSession(ctx)))
				session := egress.start(sessionCtx, conn, out, state.Identity, response.Header.Get(beewire.EgressPublicKeyHeader))
				stopLeaving := context.AfterFunc(ctx, func() {
					code := beewire.CloseStopping
					if status != nil {
						code = status.leaveCode()
					}
					leave(conn, code)
					stopSession()
				})
				live, end, moved = session.Context, session.Close, session.Moved
				forwardDone := make(chan struct{})
				go func() { defer close(forwardDone); egress.failures.forward(live, state) }()
				finish := func() { stopLeaving(); session.Close(); session.Wait(); stopSession(); <-forwardDone }
				end = finish
				if egress.dynamicAuthorization() {
					var wait func()
					syncFailures, wait = egress.startSynchronization(live, state, response.Header.Get("X-Bee-Lease"), out)
					end = func() { finish(); wait() }
				} else {
					err = egress.register(live, state, response.Header.Get("X-Bee-Lease"))
				}
				if err != nil {
					end()
					conn.CloseNow()
					metrics.disconnect()
					var failure *apiFailure
					if errors.Is(err, errInboxIdentity) || errors.Is(err, errCodexExpired) || errors.Is(err, errCodexAuthorization) || errors.As(err, &failure) && failure.Status >= 400 && failure.Status < 500 && failure.Status != 409 && failure.Status != 429 {
						if replacedDevice(err, out) {
							return nil
						}
						return err
					}
				} else {
					notify(out, slog.LevelInfo, "connect", "encrypted egress connected")
				}
			} else {
				conn.SetReadLimit(1024)
				// Keep the read loop alive until the close handshake has
				// delivered leave's close frame, then cancel it.
				readCtx, stopRead := context.WithCancel(context.WithoutCancel(ctx))
				live = conn.CloseRead(readCtx)
				stopLeaving := context.AfterFunc(ctx, func() {
					code := beewire.CloseStopping
					if status != nil {
						code = status.leaveCode()
					}
					leave(conn, code)
					stopRead()
				})
				end = func() { stopLeaving(); stopRead() }
			}
			liveness := relay.NewLiveness(conn, moved)
			var syncErr error
			stalled := false
			for live.Err() == nil && syncErr == nil {
				if egress != nil && !egress.dynamicAuthorization() && !rejectionReported {
					statusCtx, stopStatus := context.WithTimeout(live, 5*time.Second)
					var status struct {
						Status string `json:"status"`
					}
					statusErr := callState(statusCtx, httpClient(), state, "/api/bee/supply-status", "GET", nil, &status)
					stopStatus()
					if statusErr == nil && status.Status == "codex_authorization_rejected" {
						notify(out, slog.LevelError, "connect", "upstream rejected Codex authorization; supply stopped; update the official login and restart Bee, then have the operator verify and restart Hive to restore supply")
						rejectionReported = true
					}
				}
				pingStart := time.Now()
				err = liveness.Check(live)
				metrics.ping(pingStart, err)
				if err != nil {
					stalled = errors.Is(err, relay.ErrStalled)
					slog.Warn("Hive connection lost", "module", "connect", "error", err.Error())
					break
				}
				// Waiting on the failure channel lets a synchronization failure
				// end the wait at once instead of being polled for. The
				// heartbeat is what notices a link that silently stopped
				// carrying anything, which a proxy in the path makes common:
				// once it has been silent for the relay's stall limit, a
				// reconnect replaces the stalled connection Hive still holds.
				// A nil channel — every configuration without an official
				// account source — simply never fires.
				timer := time.NewTimer(heartbeatInterval)
				select {
				case syncErr = <-syncFailures:
					timer.Stop()
				case <-timer.C:
				case <-live.Done():
					timer.Stop()
				}
			}
			// A Bee that ends the connection itself says why first. With a
			// tunnel, end() closes whatever the goodbye left open.
			switch {
			case egress != nil && stalled:
				leave(conn, beewire.CloseStalled)
			case egress != nil && syncErr != nil && live.Err() == nil:
				leave(conn, beewire.CloseSyncFailed)
			default:
				conn.CloseNow()
			}
			metrics.disconnect()
			runStatusFrom(ctx).setConnection(connectionDisconnected)
			end()
			// Join synchronization before choosing a reconnect. The transport
			// may close at the same time a worker queues a terminal failure;
			// that failure must still halt instead of becoming a heartbeat retry.
			if syncErr == nil {
				select {
				case syncErr = <-syncFailures:
				default:
				}
			}
			if syncErr != nil {
				slog.Error("authorization synchronization failed", "module", "sync", "error", syncErr.Error())
				if replacedDevice(syncErr, out) {
					return nil
				}
				return syncErr
			}
		} else if response != nil && (response.StatusCode == 401 || response.StatusCode == 403) {
			if ctx.Err() != nil {
				return nil
			}
			identityErr := callState(ctx, httpClient(), state, "/api/bee/identity", "GET", nil, nil)
			if replacedDevice(identityErr, out) {
				return nil
			}
			return &apiFailure{Status: response.StatusCode, Code: "invalid_device_credential"}
		}
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			notify(out, slog.LevelWarn, "connect", "connection lost; reconnecting", "error", err.Error(), "retry_delay", delay.String())
		} else {
			notify(out, slog.LevelInfo, "connect", "connection lost; reconnecting", "retry_delay", delay.String())
		}
		deadline := time.Now().Add(delay)
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return nil
		}
		// Hive refuses a reconnect as a duplicate while it still holds a
		// connection it has not yet found dead, and lets go within its own
		// heartbeat. Backing off past that moment only adds downtime, so a
		// run of refusals retries at a short steady interval first.
		if response != nil && response.StatusCode == http.StatusConflict && conflicts < conflictRetries {
			conflicts++
			delay = conflictRetryDelay
			continue
		}
		if delay < 30*time.Second {
			delay *= 2
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
		}
	}
}

// heartbeatInterval is the pause between liveness checks of the connection.
const heartbeatInterval = 5 * time.Second

// leaveGrace bounds how long a Bee waits for Hive to take its goodbye. Over a
// working link the exchange takes a round trip; over a stalled one it never
// completes, and the reconnect that follows must not wait on it.
var leaveGrace = time.Second

// leave ends the connection with a close frame naming why (beewire's close
// codes), so Hive records a Bee that stopped or gave up on a silent link as
// that, rather than as a connection that merely ended. It returns once Hive
// has answered or leaveGrace has passed; in the second case the connection is
// still open, and closing the tunnel session is what ends it.
func leave(conn *websocket.Conn, code int) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = conn.Close(websocket.StatusCode(code), beewire.CloseReason(code))
	}()
	timer := time.NewTimer(leaveGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// conflictRetries refusals as a duplicate, conflictRetryDelay apart, outlast
// the time Hive takes to give up on a dead connection.
var (
	conflictRetries    = 15
	conflictRetryDelay = 2 * time.Second
)

func replacedDevice(err error, out io.Writer) bool {
	var failure *apiFailure
	if errors.As(err, &failure) && failure.Code == "device_replaced" {
		notify(out, slog.LevelInfo, "identity", "device replaced; old Bee stopped")
		return true
	}
	return false
}
