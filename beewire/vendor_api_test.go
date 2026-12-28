package beewire

import "testing"

func TestVendorAPIKeyPlatform(t *testing.T) {
	print := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, c := range []struct {
		key      VendorAPIKey
		platform string
	}{
		{VendorAPIKey{Vendor: "zhipu", Region: "cn", Mode: "payg", KeyFingerprint: print}, "zhipu_api"},
		{VendorAPIKey{Vendor: "zhipu", Region: "cn", Mode: "coding", KeyFingerprint: print}, "zhipu_coding"},
		// Only the mainland site is served so far.
		{VendorAPIKey{Vendor: "zhipu", Region: "intl", Mode: "payg", KeyFingerprint: print}, ""},
		{VendorAPIKey{Vendor: "kimi", Region: "cn", Mode: "payg", KeyFingerprint: print}, "kimi_api"},
		{VendorAPIKey{Vendor: "kimi", Region: "intl", Mode: "payg", KeyFingerprint: print}, ""},
		{VendorAPIKey{Vendor: "kimi", Region: "cn", Mode: "coding", KeyFingerprint: print}, "kimi_coding"},
		{VendorAPIKey{Vendor: "kimi", Region: "intl", Mode: "coding", KeyFingerprint: print}, ""},
		{VendorAPIKey{Vendor: "deepseek", Region: "cn", Mode: "payg", KeyFingerprint: print}, "deepseek_api"},
		{VendorAPIKey{Vendor: "deepseek", Region: "cn", Mode: "coding", KeyFingerprint: print}, ""},
		{VendorAPIKey{Vendor: "minimax", Region: "cn", Mode: "payg", KeyFingerprint: print}, ""},
		{VendorAPIKey{Vendor: "zhipu", Region: "cn", Mode: "plan", KeyFingerprint: print}, ""},
	} {
		if got := c.key.Platform(); got != c.platform || c.key.Valid() != (c.platform != "") {
			t.Errorf("%+v: platform %q valid %v", c.key, got, c.key.Valid())
		}
	}
	if (VendorAPIKey{Vendor: "zhipu", Region: "cn", Mode: "payg", KeyFingerprint: "short"}).Valid() {
		t.Error("an invalid fingerprint accepted")
	}
}
