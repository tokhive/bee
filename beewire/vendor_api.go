package beewire

// A compatible vendor's key (Hive ADR 0059): a vendor whose models answer
// Chat Completions and Anthropic Messages alike, so Hive forwards each
// buyer's request to the vendor's endpoint for that protocol as it is. Zhipu
// is the first.
const (
	ZhipuVendor = "zhipu"
	// VendorRegionCN is the vendor's mainland site, open.bigmodel.cn for
	// Zhipu; it is the only region served so far.
	VendorRegionCN = "cn"
	// VendorModePAYG is a key billed to the Provider's balance;
	// VendorModeCoding is a coding subscription's key, which draws on the
	// plan's windows instead and never on the balance.
	VendorModePAYG   = "payg"
	VendorModeCoding = "coding"
)

// VendorAPIKey identifies a Provider's compatible vendor key. The vendor
// bills by the key, not by the endpoint called, so the mode is the one the
// Provider chose when adding it. Only the TEE envelope contains the key.
type VendorAPIKey struct {
	Vendor         string `json:"vendor"`
	Region         string `json:"region"`
	Mode           string `json:"mode"`
	KeyFingerprint string `json:"key_fingerprint"`
}

func (k VendorAPIKey) Valid() bool {
	return k.Platform() != "" && validFingerprint(k.KeyFingerprint)
}

// Platform is the source Hive keeps the key under, one per vendor and mode:
// zhipu_api for a pay-as-you-go key, zhipu_coding for a Coding Plan key. It
// is empty for a vendor, region or mode Hive does not serve.
func (k VendorAPIKey) Platform() string {
	if k.Vendor != ZhipuVendor || k.Region != VendorRegionCN {
		return ""
	}
	switch k.Mode {
	case VendorModePAYG:
		return "zhipu_api"
	case VendorModeCoding:
		return "zhipu_coding"
	}
	return ""
}
