package bee

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokhive/bee/beewire"
	"github.com/tokhive/bee/relay"
)

// residentialConfig enables the seller's residential egress role. A Bee with
// this block accepts streams that carry a signed Hive lease and dials the
// arbitrary target the buyer named, instead of the fixed AI target allowlist.
type residentialConfig struct {
	Enabled bool `json:"enabled"`
	// HiveKey is no longer read: Hive signs leases with a key only it holds
	// and sends the verification key when the Bee connects. The field is
	// still accepted, so a configuration written for the first residential
	// release keeps loading, and a warning says to remove it.
	HiveKey string `json:"hive_key,omitempty"`
	// Ports are the destination ports a buyer may reach. Defaults to 80 and
	// 443, and accepts only those: this is a web proxy, not an open relay.
	Ports []int `json:"ports,omitempty"`
	// MaxBPS caps the rate a lease may request, whatever the token says.
	MaxBPS int64 `json:"max_bps,omitempty"`
	// MaxStreams caps concurrent streams per lease.
	MaxStreams int `json:"max_streams,omitempty"`
	// Rules cap or refuse destinations by domain suffix. Country blocks are
	// just TLD suffixes: a rule with "cn" and bps 0 refuses every .cn host.
	Rules []residentialRule `json:"rules,omitempty"`
	// AllowPrivate lets tests reach a loopback target. validate refuses it in
	// a real configuration so a shipped Bee cannot be turned into a LAN proxy.
	AllowPrivate bool `json:"allow_private,omitempty"`
}

// residentialRule caps one domain suffix and its subdomains. A zero rate
// refuses the suffix, which is how a seller blocks a site without shipping a
// blocklist service. The longest matching suffix wins, so "example.cn" beats
// "cn".
type residentialRule struct {
	Suffix string `json:"suffix"`
	BPS    int64  `json:"bps"`
}

var (
	errEgressByteCap = errors.New("residential egress byte cap reached")
	errEgressLease   = errors.New("residential egress lease rejected")
)

// residential is the seller-side data plane. Its state is per process and
// bounded by the leases Hive signed: a token cannot be replayed past its
// expiry, stream ceiling or byte ceiling.
type residential struct {
	// key verifies leases. It and seller come from the current connection:
	// Hive sends the key when the Bee connects, so a Bee never holds anything
	// that could sign a lease, and a new key reaches it on reconnection.
	key          ed25519.PublicKey
	seller       string
	ports        map[int]bool
	maxBPS       int64
	maxStreams   int
	allowPrivate bool
	rules        []residentialRule

	mu     sync.Mutex
	leases map[string]*residentialLease
	// drainLeases snapshots the leases admitted when the current drain began;
	// only those may keep opening streams while draining.
	drainLeases map[string]struct{}

	now    func() time.Time
	lookup func(context.Context, string, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

type residentialLease struct {
	expires time.Time
	streams int
	used    atomic.Int64
	bucket  *egressBucket
}

func newResidential(cfg *residentialConfig) (*residential, error) {
	if strings.TrimSpace(cfg.HiveKey) != "" {
		slog.Warn("residential.hive_key is no longer used and can be removed: Hive sends the key that verifies leases when the Bee connects", "module", "egress")
	}
	ports := cfg.Ports
	if len(ports) == 0 {
		ports = []int{80, 443}
	}
	allowed := make(map[int]bool, len(ports))
	for _, port := range ports {
		if port != 80 && port != 443 {
			return nil, fail("BEE-CONFIG-EGRESS-PORT", strconv.Itoa(port))
		}
		allowed[port] = true
	}
	maxStreams := cfg.MaxStreams
	if maxStreams <= 0 {
		maxStreams = 8
	}
	rules, err := residentialRules(cfg.Rules)
	if err != nil {
		return nil, err
	}
	return &residential{
		ports:        allowed,
		maxBPS:       cfg.MaxBPS,
		maxStreams:   maxStreams,
		allowPrivate: cfg.AllowPrivate,
		rules:        rules,
		leases:       make(map[string]*residentialLease),
		now:          time.Now,
		lookup:       net.DefaultResolver.LookupNetIP,
		dial: (&net.Dialer{
			Timeout: 10 * time.Second,
		}).DialContext,
	}, nil
}

// beginDrain snapshots the leases admitted so far. Leases created after this
// point do not join the snapshot, so a stream that was still dialing when the
// drain began cannot admit later streams on its lease.
func (r *residential) beginDrain() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drainLeases = make(map[string]struct{}, len(r.leases))
	for id := range r.leases {
		r.drainLeases[id] = struct{}{}
	}
}

// admittedLease reports whether token is a valid lease for this connection
// that this Bee had already admitted before the drain began. The decision does
// not compare Hive's lease timestamps with the local clock.
func (r *residential) admittedLease(token string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.key == nil || r.seller == "" {
		return false
	}
	lease, err := beewire.ParseEgressLease(token, r.key, r.now())
	if err != nil || lease.Seller != r.seller {
		return false
	}
	_, ok := r.drainLeases[lease.ID]
	return ok
}

// serve handles one stream whose open metadata carried a lease. stream is an
// io.ReadWriteCloser so the policy and bridge can be exercised without a live
// Hive tunnel.
func (r *residential) serve(ctx context.Context, stream io.ReadWriteCloser, hostport, token string) {
	defer stream.Close()
	seller, key := r.connection()
	if key == nil {
		residentialReject(hostport, "key", errEgressLease)
		return
	}
	lease, err := beewire.ParseEgressLease(token, key, r.now())
	if err != nil {
		residentialReject(hostport, "lease", err)
		return
	}
	if seller == "" || lease.Seller != seller {
		residentialReject(hostport, "seller", errEgressLease)
		return
	}
	host, port, err := beewire.ParseEgressHostPort(hostport)
	if err != nil || !r.ports[port] || beewire.NumericEgressHost(host) {
		residentialReject(hostport, "target", errEgressLease)
		return
	}
	ruleBPS, allowed := r.rule(host)
	if !allowed {
		residentialReject(hostport, "rule", errEgressLease)
		return
	}
	addresses, err := r.lookup(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		residentialReject(hostport, "resolve", err)
		return
	}
	target, ok := r.destination(addresses, lease.Family)
	if !ok {
		residentialReject(hostport, "destination", errEgressLease)
		return
	}
	// The buyer paid for lease.BPS and the seller's ceiling may only tighten
	// it. That rate belongs to the lease, not to one stream, so it is the same
	// whichever host admitted the first stream; a suffix rule tightens the one
	// stream it matched instead.
	leaseBPS := lease.BPS
	if r.maxBPS > 0 && (leaseBPS <= 0 || leaseBPS > r.maxBPS) {
		leaseBPS = r.maxBPS
	}
	state, ok := r.admit(lease, leaseBPS)
	if !ok {
		residentialReject(hostport, "admission", errEgressLease)
		return
	}
	defer r.release(lease.ID)

	upstream, err := r.dial(ctx, "tcp", net.JoinHostPort(target.String(), strconv.Itoa(port)))
	if err != nil {
		residentialReject(hostport, "dial", err)
		return
	}
	defer upstream.Close()

	meter := &egressMeter{
		Conn:   upstream,
		limit:  lease.ByteCap,
		used:   &state.used,
		bucket: state.bucket,
		rule:   newEgressBucket(ruleBPS),
		ctx:    ctx,
	}
	egressDebug("residential stream opened for %q via %s", hostport, target)
	relay.Bridge(ctx, stream, meter)
	egressDebug("residential stream for %q closed after %d bytes", hostport, state.used.Load())
}

// connection is the device ID this Bee connected as and the key Hive sent
// on that connection. They are read on every stream, so the connection that
// sets them on a reconnect and the streams still open take the same lock.
func (r *residential) connection() (string, ed25519.PublicKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seller, r.key
}

// setConnection records the device ID and lease key of the connection that
// will serve streams. A nil key refuses every lease until Hive sends one.
func (r *residential) setConnection(id string, key ed25519.PublicKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seller, r.key = id, key
}

// residentialRules normalises the configured suffixes and orders them longest
// first, so matching needs no per-request sort. Hosts are lowercased when
// parsed, so the suffix is too.
func residentialRules(config []residentialRule) ([]residentialRule, error) {
	rules := make([]residentialRule, 0, len(config))
	for _, rule := range config {
		suffix := strings.ToLower(strings.TrimSpace(rule.Suffix))
		suffix = strings.TrimPrefix(suffix, ".")
		if suffix == "" || rule.BPS < 0 || strings.ContainsAny(suffix, "/* \t:@") {
			return nil, fail("BEE-CONFIG-EGRESS-RULE", rule.Suffix)
		}
		rules = append(rules, residentialRule{Suffix: suffix, BPS: rule.BPS})
	}
	sort.Slice(rules, func(i, j int) bool { return len(rules[i].Suffix) > len(rules[j].Suffix) })
	return rules, nil
}

// rule returns the rate the matching suffix allows and whether the host may be
// reached at all.
func (r *residential) rule(host string) (bps int64, allowed bool) {
	for _, rule := range r.rules {
		if host == rule.Suffix || strings.HasSuffix(host, "."+rule.Suffix) {
			return rule.BPS, rule.BPS > 0
		}
	}
	return 0, true
}

// destination picks the first resolved address the policy allows, preferring
// the family the lease advertises. Every candidate is checked; a hostname that
// resolves to a private address is refused rather than dialled.
func (r *residential) destination(addresses []netip.Addr, family string) (netip.Addr, bool) {
	ordered := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		address = address.Unmap()
		if family == "v4" && address.Is4() || family == "v6" && address.Is6() && !address.Is4() {
			ordered = append(ordered, address)
		}
	}
	for _, address := range addresses {
		address = address.Unmap()
		if !slices.Contains(ordered, address) {
			ordered = append(ordered, address)
		}
	}
	for _, address := range ordered {
		if r.allowPrivate || !beewire.BlockedEgressAddr(address) {
			return address, true
		}
	}
	return netip.Addr{}, false
}

// admit reserves one stream slot and refuses an expired, exhausted or
// over-subscribed lease. Bytes are charged by the meter and survive the
// stream, so closing and reopening does not reset the cap. The rate bucket is
// created once per lease for the same reason: the ceiling is the lease's, and
// every stream of it draws from the same budget.
func (r *residential) admit(lease beewire.EgressLease, bps int64) (*residentialLease, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	r.cleanupLocked(now)
	state := r.leases[lease.ID]
	if state == nil {
		state = &residentialLease{expires: time.Unix(lease.Expires, 0), bucket: newEgressBucket(bps)}
		r.leases[lease.ID] = state
	}
	if !now.Before(state.expires) || state.used.Load() >= lease.ByteCap ||
		state.streams >= lease.MaxStreams || state.streams >= r.maxStreams {
		return nil, false
	}
	state.streams++
	return state, true
}

func (r *residential) release(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if state := r.leases[id]; state != nil && state.streams > 0 {
		state.streams--
	}
}

// cleanupLocked forgets leases whose time is up and which have no stream left.
func (r *residential) cleanupLocked(now time.Time) {
	for id, state := range r.leases {
		if state.streams == 0 && !now.Before(state.expires) {
			delete(r.leases, id)
		}
	}
}

func residentialReject(hostport, reason string, err error) {
	if err == nil {
		err = errEgressLease
	}
	slog.Warn("residential egress rejected", "module", "egress", "host", hostport, "reason", reason, "error", err)
}

// egressMeter enforces the lease's byte ceiling and optional rate across both
// directions. A cap breach closes the bridge by returning an error.
type egressMeter struct {
	net.Conn
	limit  int64
	used   *atomic.Int64
	bucket *egressBucket
	// rule is the matched suffix rule's own bucket. It is per stream, so one
	// stream to a capped host does not slow the hostless streams beside it.
	rule *egressBucket
	ctx  context.Context
}

func (m *egressMeter) Read(p []byte) (int, error) {
	n, err := m.Conn.Read(p)
	if n > 0 {
		if !m.charge(n) {
			return 0, errEgressByteCap
		}
		m.shape(n)
	}
	return n, err
}

// shape waits for room in both buckets: the lease's shared ceiling and, when
// the target matched a rule, that rule's ceiling for this stream. take is a
// no-op for a missing bucket, so an unlimited stream passes straight through.
func (m *egressMeter) shape(n int) {
	m.bucket.take(m.ctx, n)
	m.rule.take(m.ctx, n)
}

func (m *egressMeter) Write(p []byte) (int, error) {
	remaining := m.limit - m.used.Load()
	if remaining <= 0 {
		return 0, errEgressByteCap
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	m.shape(len(p))
	n, err := m.Conn.Write(p)
	if n > 0 {
		m.charge(n)
	}
	return n, err
}

func (m *egressMeter) charge(n int) bool {
	if n <= 0 {
		return true
	}
	total := m.used.Add(int64(n))
	if total > m.limit {
		m.used.CompareAndSwap(total, m.limit)
		return false
	}
	return true
}

// egressBucket is a one-second-burst token bucket. It shapes the seller's
// uplink without a dependency on a rate library.
type egressBucket struct {
	mu     sync.Mutex
	rate   float64
	tokens float64
	last   time.Time
}

func newEgressBucket(bps int64) *egressBucket {
	if bps <= 0 {
		return nil
	}
	return &egressBucket{rate: float64(bps) / 8}
}

func (b *egressBucket) take(ctx context.Context, n int) {
	if b == nil || n <= 0 {
		return
	}
	b.mu.Lock()
	now := time.Now()
	if b.last.IsZero() {
		b.last = now
		b.tokens = b.rate
	}
	b.tokens += now.Sub(b.last).Seconds() * b.rate
	b.last = now
	// The burst is one second's worth. The balance is allowed to go negative:
	// a caller keeps the debt it took, so the next caller waits for that debt
	// as well as its own. Resetting to zero let concurrent takers each wait
	// only their own deficit and then run together, at N times the rate.
	if b.tokens > b.rate {
		b.tokens = b.rate
	}
	b.tokens -= float64(n)
	wait := 0.0
	if b.tokens < 0 {
		wait = -b.tokens / b.rate
	}
	b.mu.Unlock()
	if wait <= 0 {
		return
	}
	timer := time.NewTimer(time.Duration(wait * float64(time.Second)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}
