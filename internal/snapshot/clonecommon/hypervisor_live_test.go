package clonecommon

import "testing"

func TestLiveUpgradeRefusal(t *testing.T) {
	for _, c := range []struct {
		src, dst string
		ok       bool
	}{
		{"v55.0", "v55.0", true},  // swiftletd-only upgrade
		{"v54.0", "v55.0", true},  // n-1
		{"v53.0", "v55.0", true},  // n-2, the edge
		{"v52.0", "v55.0", false}, // n-3
		{"v56.0", "v55.0", false}, // downgrade
		{"v55.1", "v55.0", false}, // minor downgrade
		{"v55.0", "v55.1", true},
		{"v54.0-3-gabc1234", "v55.0", true},
		{"", "v55.0", false}, // launcher that does not report it
		{"garbage", "v55.0", false},
	} {
		got := LiveUpgradeRefusal(c.src, c.dst)
		if (got == "") != c.ok {
			t.Errorf("%s -> %s: refusal %q, want allowed=%v", c.src, c.dst, got, c.ok)
		}
	}
}
