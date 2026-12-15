package beewire

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func testEgressKey() []byte {
	key := make([]byte, EgressKeyBytes)
	for i := range key {
		key[i] = byte(i + 7)
	}
	return key
}

// testEgressKeys is Hive's signing key from the test seed and the public key
// a Bee verifies with.
func testEgressKeys(t *testing.T, seed []byte) (ed25519.PrivateKey, ed25519.PublicKey) {
	t.Helper()
	signer, err := EgressSigningKey(seed)
	if err != nil {
		t.Fatal(err)
	}
	return signer, signer.Public().(ed25519.PublicKey)
}

func testLease(now time.Time) EgressLease {
	return EgressLease{
		Version:    EgressLeaseVersion,
		ID:         "lease-1",
		JTI:        "jti-1",
		Seller:     "provider-1",
		Buyer:      "buyer-1",
		Transport:  EgressRelay,
		Policy:     EgressPolicyV1,
		NotBefore:  now.Unix(),
		Expires:    now.Add(time.Hour).Unix(),
		ByteCap:    1 << 20,
		BPS:        20_000_000,
		MaxStreams: 4,
	}
}

func TestEgressLeaseRoundTrip(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key, verifier := testEgressKeys(t, testEgressKey())
	want := testLease(now)
	token, err := SignEgressLease(key, want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseEgressLease(token, verifier, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("lease round trip = %+v, want %+v", got, want)
	}
}

func TestEgressLeaseRejectsTampering(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key, verifier := testEgressKeys(t, testEgressKey())
	token, err := SignEgressLease(key, testLease(now))
	if err != nil {
		t.Fatal(err)
	}
	// Flip a bit inside the signature: the last base64 character also
	// carries padding bits the decoder drops, so editing it proves nothing.
	payload, signature, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		t.Fatal(err)
	}
	raw[0] ^= 1
	tampered := payload + "." + base64.RawURLEncoding.EncodeToString(raw)
	if _, err := ParseEgressLease(tampered, verifier, now); !errors.Is(err, ErrEgressLeaseSignature) {
		t.Fatalf("tampered token error = %v, want signature", err)
	}
	seed := testEgressKey()
	seed[0]++
	_, other := testEgressKeys(t, seed)
	if _, err := ParseEgressLease(token, other, now); !errors.Is(err, ErrEgressLeaseSignature) {
		t.Fatalf("wrong key error = %v, want signature", err)
	}
}

func TestEgressLeaseLifecycleChecks(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key, verifier := testEgressKeys(t, testEgressKey())
	lease := testLease(now)
	token, err := SignEgressLease(key, lease)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseEgressLease(token, verifier, time.Unix(lease.Expires, 0)); !errors.Is(err, ErrEgressLeaseExpired) {
		t.Fatalf("expired error = %v, want expired", err)
	}
	other := lease
	other.Transport = EgressDirect
	other.ID = "lease-2"
	direct, _ := SignEgressLease(key, other)
	if _, err := ParseEgressLease(direct, verifier, now); !errors.Is(err, ErrEgressLeaseTransport) {
		t.Fatalf("direct transport error = %v, want transport", err)
	}
	old := lease
	old.Policy = "egress-policy-v0"
	old.ID = "lease-3"
	mismatch, _ := SignEgressLease(key, old)
	if _, err := ParseEgressLease(mismatch, verifier, now); !errors.Is(err, ErrEgressLeasePolicy) {
		t.Fatalf("policy error = %v, want policy", err)
	}
	bad := lease
	bad.MaxStreams = 0
	if _, err := SignEgressLease(key, bad); !errors.Is(err, ErrEgressLeaseMalformed) {
		t.Fatalf("unsigned malformed lease error = %v, want malformed", err)
	}
}

func TestEgressKeyDecoding(t *testing.T) {
	key := testEgressKey()
	for _, value := range []string{
		base64RawURL(key), base64Std(key),
	} {
		got, err := EgressKey(value)
		if err != nil || string(got) != string(key) {
			t.Fatalf("EgressKey(%q) = %x, %v", value, got, err)
		}
	}
	if _, err := EgressKey("short"); err == nil {
		t.Fatal("short key accepted")
	}
}

func base64RawURL(key []byte) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	return encodeBase64(key, alphabet, false)
}

func base64Std(key []byte) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	return encodeBase64(key, alphabet, true)
}

func encodeBase64(src []byte, alphabet string, padding bool) string {
	out := make([]byte, 0, (len(src)+2)/3*4)
	for i := 0; i < len(src); i += 3 {
		var chunk [3]byte
		n := copy(chunk[:], src[i:])
		out = append(out, alphabet[chunk[0]>>2])
		out = append(out, alphabet[(chunk[0]&0x03)<<4|chunk[1]>>4])
		if n > 1 {
			out = append(out, alphabet[(chunk[1]&0x0f)<<2|chunk[2]>>6])
		} else if padding {
			out = append(out, '=')
		}
		if n > 2 {
			out = append(out, alphabet[chunk[2]&0x3f])
		} else if padding {
			out = append(out, '=')
		}
	}
	return string(out)
}

func TestBlockedEgressAddr(t *testing.T) {
	blocked := []string{
		"0.0.0.0", "10.1.2.3", "127.0.0.1", "169.254.1.1", "100.64.0.1",
		"192.0.2.10", "198.18.0.1", "203.0.113.9", "224.0.0.1", "255.255.255.255",
		"::1", "::", "fe80::1", "fc00::1", "2001:db8::1", "::ffff:10.0.0.1",
		"64:ff9b::7f00:1", "64:ff9b:1::7f00:1", "2002:7f00:0001::1",
	}
	for _, text := range blocked {
		if !BlockedEgressAddr(netip.MustParseAddr(text)) {
			t.Errorf("%s allowed", text)
		}
	}
	for _, text := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if BlockedEgressAddr(netip.MustParseAddr(text)) {
			t.Errorf("%s blocked", text)
		}
	}
}

func TestNumericEgressHost(t *testing.T) {
	for _, host := range []string{"1.2.3.4", "127.1", "2130706433", "0x7f000001", "::1", "123"} {
		if !NumericEgressHost(host) {
			t.Errorf("%q not treated as numeric", host)
		}
	}
	for _, host := range []string{"example.com", "api.example.com", "a1.example"} {
		if NumericEgressHost(host) {
			t.Errorf("%q treated as numeric", host)
		}
	}
}

func TestParseEgressHostPort(t *testing.T) {
	host, port, err := ParseEgressHostPort("Example.COM:443")
	if err != nil || host != "example.com" || port != 443 {
		t.Fatalf("parse = %q, %d, %v", host, port, err)
	}
	for _, value := range []string{"example.com", "example.com:0", "example.com:70000", ":443", "[::1]"} {
		if _, _, err := ParseEgressHostPort(value); err == nil {
			t.Errorf("%q accepted", value)
		}
	}
}

// An absolute name is the same host as the name without its trailing dot, so
// the parser drops the dot instead of leaving a rule or policy check to miss.
func TestEgressHostPortDropsAbsoluteNameDot(t *testing.T) {
	host, port, err := ParseEgressHostPort("Example.CN.:443")
	if err != nil || host != "example.cn" || port != 443 {
		t.Fatalf("ParseEgressHostPort = %q, %d, %v", host, port, err)
	}
	if _, _, err := ParseEgressHostPort(".:443"); err == nil {
		t.Fatal("a bare dot was accepted as a host")
	}
}

// A version 1 lease was signed with the HMAC key every seller held; this
// build refuses its layout even when the signature checks out.
func TestEgressLeaseRefusesVersionOne(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	key, verifier := testEgressKeys(t, testEgressKey())
	lease := testLease(now)
	lease.Version = 1
	token, err := SignEgressLease(key, lease)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseEgressLease(token, verifier, now); !errors.Is(err, ErrEgressLeaseMalformed) {
		t.Fatalf("version 1 error = %v, want malformed", err)
	}
}

func TestEgressPublicKeyHeader(t *testing.T) {
	_, verifier := testEgressKeys(t, testEgressKey())
	got, err := ParseEgressPublicKey(EncodeEgressPublicKey(verifier))
	if err != nil || !got.Equal(verifier) {
		t.Fatalf("public key round trip = %x, %v", got, err)
	}
	for _, value := range []string{"", "short", base64Std(testEgressKey()) + "AAAA"} {
		if _, err := ParseEgressPublicKey(value); err == nil {
			t.Fatalf("ParseEgressPublicKey(%q) accepted", value)
		}
	}
	// The verification key cannot stand in for the signing key.
	if _, err := SignEgressLease(ed25519.PrivateKey(verifier), testLease(time.Now())); err == nil {
		t.Fatal("signed with a public key")
	}
}
