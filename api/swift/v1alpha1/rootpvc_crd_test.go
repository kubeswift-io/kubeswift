package v1alpha1

import (
	"os"
	"strings"
	"testing"
)

// The admission webhook is off by default, so the CRDs themselves keep
// rootPVCRef immutable and out of a pool's template, where every replica would
// boot from the same disk.
func TestRootPVCRefCRDRules(t *testing.T) {
	for _, dir := range []string{"../../../config/crd/bases", "../../../charts/kubeswift/crds"} {
		for crd, rule := range map[string]string{
			"swiftguests":     "self.rootPVCRef == oldSelf.rootPVCRef",
			"swiftguestpools": "!has(self.template.spec.rootPVCRef)",
		} {
			raw, err := os.ReadFile(dir + "/swift.kubeswift.io_" + crd + ".yaml")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), rule) {
				t.Errorf("%s/%s: rule %q is missing", dir, crd, rule)
			}
		}
	}
}
