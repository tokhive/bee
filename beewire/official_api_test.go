package beewire

import (
	"strings"
	"testing"
	"time"
)

func TestOfficialAPIStatusQuota(t *testing.T) {
	print := strings.Repeat("a", 64)
	used := func(n int) *int { return &n }
	window := QuotaWindow{Seconds: 18000, UsedPercent: used(40), ResetAt: time.Now()}
	for _, tc := range []struct {
		name  string
		quota *KeyQuota
		want  bool
	}{
		{"none", nil, true},
		{"plan and windows", &KeyQuota{ObservedAt: time.Now(), Plan: "lite", Windows: []QuotaWindow{window, {Seconds: 604800, UsedPercent: used(100)}}}, true},
		{"unknown use", &KeyQuota{ObservedAt: time.Now(), Windows: []QuotaWindow{{Seconds: 18000}}}, true},
		{"no window", &KeyQuota{ObservedAt: time.Now(), Plan: "lite", Windows: []QuotaWindow{}}, false},
		{"unobserved", &KeyQuota{Windows: []QuotaWindow{window}}, false},
		{"overused", &KeyQuota{ObservedAt: time.Now(), Windows: []QuotaWindow{{Seconds: 18000, UsedPercent: used(101)}}}, false},
		{"no length", &KeyQuota{ObservedAt: time.Now(), Windows: []QuotaWindow{{Seconds: 0}}}, false},
		{"plan with a space", &KeyQuota{ObservedAt: time.Now(), Plan: "lite plan", Windows: []QuotaWindow{window}}, false},
		{"too many windows", &KeyQuota{ObservedAt: time.Now(), Windows: []QuotaWindow{window, window, window, window, window}}, false},
	} {
		status := OfficialAPIStatus{Lease: "lease", KeyFingerprint: print, Models: []string{"glm-5.4"}, Quota: tc.quota}
		if got := status.Valid(); got != tc.want {
			t.Errorf("%s: Valid() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
