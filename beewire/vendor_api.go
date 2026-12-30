package beewire

// A compatible vendor's key (Hive ADR 0059): a vendor whose models answer
// Chat Completions and Anthropic Messages alike, so Hive forwards each
// buyer's request to the vendor's endpoint for that protocol as it is. Zhipu
// was the first; Kimi is the second (Hive ADR 0063) and DeepSeek the third
// (Hive ADR 0066).
const (
	ZhipuVendor    = "zhipu"
	KimiVendor     = "kimi"
	DeepSeekVendor = "deepseek"
	// VendorRegionCN is the vendor's mainland site, open.bigmodel.cn for
	// Zhipu, api.moonshot.cn and api.kimi.com for Kimi; it is the only
	// region served so far. DeepSeek has one site for everyone,
	// api.deepseek.com, and its keys name this region.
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

// vendorPlatforms is the source Hive keeps each kind of vendor key under, by
// vendor, region and mode.
var vendorPlatforms = map[[3]string]string{
	{ZhipuVendor, VendorRegionCN, VendorModePAYG}:    "zhipu_api",
	{ZhipuVendor, VendorRegionCN, VendorModeCoding}:  "zhipu_coding",
	{KimiVendor, VendorRegionCN, VendorModePAYG}:     "kimi_api",
	{KimiVendor, VendorRegionCN, VendorModeCoding}:   "kimi_coding",
	{DeepSeekVendor, VendorRegionCN, VendorModePAYG}: "deepseek_api",
}

// Platform is the source Hive keeps the key under, one per vendor and mode:
// zhipu_api for a pay-as-you-go key, zhipu_coding for a Coding Plan key,
// kimi_coding for a Kimi Code membership key, deepseek_api for a DeepSeek key.
// It is empty for a vendor, region or mode Hive does not serve.
func (k VendorAPIKey) Platform() string {
	return vendorPlatforms[[3]string{k.Vendor, k.Region, k.Mode}]
}
