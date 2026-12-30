package bee

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/tokhive/bee/beewire"
)

// residentialKey is the signing key a test Hive holds; the Bee only ever
// gets its public half.
func residentialKey() ed25519.PrivateKey {
	seed := make([]byte, beewire.EgressKeyBytes)
	for i := range seed {
		seed[i] = byte(31 - i)
	}
	return ed25519.NewKeyFromSeed(seed)
}

// echoListener accepts connections and echoes them until closed.
func echoListener(t *testing.T) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String(), func() {
		close(done)
		listener.Close()
		wg.Wait()
	}
}

func residentialForTest(t *testing.T, target string, allowPrivate bool) (*residential, ed25519.PrivateKey) {
	t.Helper()
	key := residentialKey()
	plane, err := newResidential(&residentialConfig{
		Enabled:      true,
		Ports:        []int{80},
		MaxStreams:   2,
		AllowPrivate: allowPrivate,
	})
	if err != nil {
		t.Fatal(err)
	}
	plane.setConnection("seller-1", key.Public().(ed25519.PublicKey))
	plane.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	plane.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, target)
	}
	return plane, key
}

func residentialToken(t *testing.T, key ed25519.PrivateKey, lease beewire.EgressLease) string {
	t.Helper()
	if lease.Version == 0 {
		lease.Version = beewire.EgressLeaseVersion
	}
	if lease.Transport == "" {
		lease.Transport = beewire.EgressRelay
	}
	if lease.Policy == "" {
		lease.Policy = beewire.EgressPolicyV1
	}
	if lease.MaxStreams == 0 {
		lease.MaxStreams = 1
	}
	if lease.ByteCap == 0 {
		lease.ByteCap = 1 << 20
	}
	if lease.Seller == "" {
		lease.Seller = "seller-1"
	}
	if lease.ID == "" {
		lease.ID = "lease-1"
	}
	if lease.JTI == "" {
		lease.JTI = "jti-1"
	}
	if lease.NotBefore == 0 {
		lease.NotBefore = time.Now().Add(-time.Minute).Unix()
	}
	if lease.Expires == 0 {
		lease.Expires = time.Now().Add(time.Hour).Unix()
	}
	token, err := beewire.SignEgressLease(key, lease)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestResidentialEcho(t *testing.T) {
	target, stop := echoListener(t)
	defer stop()
	plane, key := residentialForTest(t, target, true)
	token := residentialToken(t, key, beewire.EgressLease{ID: "echo"})
	server, client := net.Pipe()
	defer client.Close()
	go plane.serve(context.Background(), server, "target.test:80", token)

	if _, err := client.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("echo = %q", got)
	}
	plane.mu.Lock()
	used := plane.leases["echo"].used.Load()
	plane.mu.Unlock()
	if used != 10 {
		t.Fatalf("metered bytes = %d, want 10", used)
	}
}

func TestResidentialRejections(t *testing.T) {
	target, stop := echoListener(t)
	defer stop()
	now := time.Now()
	cases := []struct {
		name  string
		host  string
		token func(*testing.T, *residential, []byte) string
	}{
		{"expired", "target.test:80", func(t *testing.T, _ *residential, key []byte) string {
			return residentialToken(t, key, beewire.EgressLease{ID: "expired", NotBefore: now.Add(-2 * time.Hour).Unix(), Expires: now.Add(-time.Hour).Unix()})
		}},
		{"wrong seller", "target.test:80", func(t *testing.T, _ *residential, key []byte) string {
			return residentialToken(t, key, beewire.EgressLease{ID: "seller", Seller: "seller-2"})
		}},
		{"wrong signature", "target.test:80", func(t *testing.T, _ *residential, key []byte) string {
			other := append([]byte(nil), key...)
			other[0] ^= 0xff
			return residentialToken(t, other, beewire.EgressLease{ID: "signature"})
		}},
		{"port", "target.test:8443", func(t *testing.T, _ *residential, key []byte) string {
			return residentialToken(t, key, beewire.EgressLease{ID: "port"})
		}},
		{"literal", "127.0.0.1:80", func(t *testing.T, _ *residential, key []byte) string {
			return residentialToken(t, key, beewire.EgressLease{ID: "literal"})
		}},
		{"blocked destination", "target.test:80", func(t *testing.T, plane *residential, key []byte) string {
			plane.allowPrivate = false
			plane.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
			return residentialToken(t, key, beewire.EgressLease{ID: "blocked"})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plane, key := residentialForTest(t, target, true)
			token := tc.token(t, plane, key)
			server, client := net.Pipe()
			defer client.Close()
			go plane.serve(context.Background(), server, tc.host, token)
			_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err := client.Read(make([]byte, 1)); err == nil {
				t.Fatal("rejected stream stayed open")
			}
		})
	}
}

// A suffix rule caps its own stream wherever the lease's earlier streams went.
// Before, the first stream's rate built the lease's one bucket, so a stream to
// an uncapped host left a later, capped host uncapped.
func TestResidentialRuleRateAppliesPerStream(t *testing.T) {
	target, stop := echoListener(t)
	defer stop()
	plane, key := residentialForTest(t, target, true)
	plane.rules = []residentialRule{{Suffix: "target.test", BPS: 800}}
	token := residentialToken(t, key, beewire.EgressLease{ID: "rule-rate", MaxStreams: 2, BPS: 8_000_000})

	first, client := net.Pipe()
	defer client.Close()
	go plane.serve(context.Background(), first, "other.test:80", token)
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}

	second, limited := net.Pipe()
	defer limited.Close()
	go plane.serve(context.Background(), second, "target.test:80", token)
	_ = limited.SetDeadline(time.Now().Add(10 * time.Second))
	start := time.Now()
	if _, err := limited.Write(make([]byte, 300)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(limited, make([]byte, 300)); err != nil {
		t.Fatal(err)
	}
	// 800 bps is 100 bytes a second and a bucket starts with one second of
	// tokens, so 300 bytes take about two seconds.
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Fatalf("the rule-limited stream finished in %s", elapsed)
	}
}

// Concurrent takers share the bucket: each waits for the debt the ones before
// it left, so four streams cannot take four times the paid rate.
func TestEgressBucketSharesTheRate(t *testing.T) {
	bucket := newEgressBucket(800) // 100 bytes a second, a one second burst
	if bucket == nil {
		t.Fatal("no bucket")
	}
	start := time.Now()
	finished := make(chan time.Duration, 4)
	var group sync.WaitGroup
	for i := 0; i < 4; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			bucket.take(context.Background(), 100)
			finished <- time.Since(start)
		}()
	}
	group.Wait()
	close(finished)
	var last time.Duration
	for elapsed := range finished {
		if elapsed > last {
			last = elapsed
		}
	}
	// The burst covers 100 bytes. The other 300 wait at 100 bytes a second, so
	// the last taker finishes near three seconds, not near one.
	if last < 2*time.Second {
		t.Fatalf("four takers of 100 bytes finished in %s", last)
	}
}

func TestResidentialByteCap(t *testing.T) {
	target, stop := echoListener(t)
	defer stop()
	plane, key := residentialForTest(t, target, true)
	token := residentialToken(t, key, beewire.EgressLease{
		ID:      "cap",
		ByteCap: 4,
	})
	server, client := net.Pipe()
	defer client.Close()
	go plane.serve(context.Background(), server, "target.test:80", token)
	_ = client.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = client.Write([]byte("0123456789"))
	buf := make([]byte, 16)
	_, _ = client.Read(buf)
	plane.mu.Lock()
	used := plane.leases["cap"].used.Load()
	plane.mu.Unlock()
	if used != 4 {
		t.Fatalf("used = %d, want the 4 byte cap", used)
	}
}

func TestResidentialAdmission(t *testing.T) {
	plane, key := residentialForTest(t, "127.0.0.1:9", true)
	token := residentialToken(t, key, beewire.EgressLease{ID: "admit", MaxStreams: 1, ByteCap: 10})
	lease, err := beewire.ParseEgressLease(token, key.Public().(ed25519.PublicKey), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := plane.admit(lease, 8_000_000); !ok {
		t.Fatal("first stream refused")
	}
	if _, ok := plane.admit(lease, 8_000_000); ok {
		t.Fatal("second stream admitted past MaxStreams")
	}
	plane.release(lease.ID)
	state, ok := plane.admit(lease, 8_000_000)
	if !ok {
		t.Fatal("stream slot not released")
	}
	// The rate is the lease's, so a second stream draws on the same bucket.
	if state.bucket == nil {
		t.Fatal("a paid rate produced no bucket")
	}
	if other := plane.leases[lease.ID]; other.bucket != state.bucket {
		t.Fatal("each stream got its own rate bucket")
	}
	plane.mu.Lock()
	plane.leases[lease.ID].used.Store(10)
	plane.mu.Unlock()
	if _, ok := plane.admit(lease, 8_000_000); ok {
		t.Fatal("exhausted lease admitted")
	}
}

func TestResidentialDomainRules(t *testing.T) {
	plane, err := newResidential(&residentialConfig{
		Enabled: true,
		Rules: []residentialRule{
			{Suffix: "CN", BPS: 0},
			{Suffix: ".example.cn", BPS: 1000},
			{Suffix: "example.com", BPS: 2000},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		host    string
		bps     int64
		allowed bool
	}{
		{"a.example.cn", 1000, true},
		{"b.cn", 0, false},
		{"example.com", 2000, true},
		{"notexample.com", 0, true},
		{"example.cn.evil.net", 0, true},
	} {
		bps, allowed := plane.rule(test.host)
		if bps != test.bps || allowed != test.allowed {
			t.Fatalf("%q rule = (%d, %v), want (%d, %v)", test.host, bps, allowed, test.bps, test.allowed)
		}
	}
}

func TestResidentialRuleValidation(t *testing.T) {
	for _, rule := range []residentialRule{
		{Suffix: "", BPS: 1000},
		{Suffix: " ", BPS: 1000},
		{Suffix: "a/b", BPS: 0},
		{Suffix: "example.com", BPS: -1},
	} {
		_, err := newResidential(&residentialConfig{
			Enabled: true,
			Rules:   []residentialRule{rule},
		})
		if err == nil {
			t.Fatalf("accepted rule %+v", rule)
		}
	}
}

func TestResidentialRuleDeniesStream(t *testing.T) {
	plane, key := residentialForTest(t, "127.0.0.1:1", true)
	plane.rules, _ = residentialRules([]residentialRule{{Suffix: "blocked.test", BPS: 0}})
	dialled := false
	plane.dial = func(context.Context, string, string) (net.Conn, error) {
		dialled = true
		return nil, errEgressLease
	}
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		plane.serve(context.Background(), server, "blocked.test:80", residentialToken(t, key, beewire.EgressLease{}))
		close(done)
	}()
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := client.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("denied stream read n=%d err=%v", n, err)
	}
	<-done
	if dialled {
		t.Fatal("a denied host was dialled")
	}
}

// A seller's suffix rule must also match the absolute form of a name, or a
// buyer can evade the block by adding one dot.
func TestResidentialRuleDeniesAbsoluteName(t *testing.T) {
	for _, host := range []string{"blocked.test:80", "blocked.test.:80", "BLOCKED.TEST.:80"} {
		t.Run(host, func(t *testing.T) {
			plane, key := residentialForTest(t, "127.0.0.1:1", true)
			plane.rules, _ = residentialRules([]residentialRule{{Suffix: "blocked.test", BPS: 0}})
			dialled := false
			plane.dial = func(context.Context, string, string) (net.Conn, error) {
				dialled = true
				return nil, errEgressLease
			}
			client, server := net.Pipe()
			defer client.Close()
			done := make(chan struct{})
			go func() {
				plane.serve(context.Background(), server, host, residentialToken(t, key, beewire.EgressLease{}))
				close(done)
			}()
			client.SetReadDeadline(time.Now().Add(2 * time.Second))
			if n, err := client.Read(make([]byte, 1)); n != 0 || err == nil {
				t.Fatalf("denied stream read n=%d err=%v", n, err)
			}
			<-done
			if dialled {
				t.Fatal("a denied host was dialled")
			}
		})
	}
}

// refusedStream serves one stream with token and reports whether the target
// was dialled: a refused lease closes the stream without dialling.
func refusedStream(t *testing.T, plane *residential, token string) bool {
	t.Helper()
	dialled := false
	plane.dial = func(context.Context, string, string) (net.Conn, error) {
		dialled = true
		return nil, errEgressLease
	}
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		plane.serve(context.Background(), server, "target.test:80", token)
		close(done)
	}()
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, err := client.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatalf("refused stream read n=%d err=%v", n, err)
	}
	<-done
	return dialled
}

// Until Hive sends its key on a connection, every lease is refused rather
// than trusted unverified.
func TestResidentialRefusesLeasesWithoutHiveKey(t *testing.T) {
	plane, key := residentialForTest(t, "127.0.0.1:1", true)
	plane.setConnection("seller-1", nil)
	if refusedStream(t, plane, residentialToken(t, key, beewire.EgressLease{})) {
		t.Fatal("a lease was served with no key from Hive")
	}
}

// A lease signed by any key but the one Hive sent is refused, whoever made it.
func TestResidentialRefusesLeasesFromAnotherKey(t *testing.T) {
	plane, _ := residentialForTest(t, "127.0.0.1:1", true)
	forger := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	if refusedStream(t, plane, residentialToken(t, forger, beewire.EgressLease{})) {
		t.Fatal("a lease from another key was served")
	}
}

// A configuration written for the first residential release still loads:
// hive_key is accepted and ignored.
func TestResidentialIgnoresLegacyHiveKey(t *testing.T) {
	plane, err := newResidential(&residentialConfig{Enabled: true, HiveKey: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"})
	if err != nil {
		t.Fatal(err)
	}
	if seller, key := plane.connection(); seller != "" || key != nil {
		t.Fatalf("hive_key was used: %q %x", seller, key)
	}
}
