package csi

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// maxName keeps a generated name a valid label value (63) with room for the
// "-att-xxxxx" suffix of the attachment pods the attachment controller makes.
const maxName = 52

// volumeID is the infrastructure PVC name (and the CSI volume id) for a CSI
// volume name in a tenant cluster: stable, so a retried CreateVolume finds the
// claim it created.
func volumeID(cluster, name string) string {
	return boundedName(cluster+"-"+name, cluster+"/"+name)
}

// attachmentName is the SwiftVolumeAttachment of a volume on a guest.
func attachmentName(volume, guest string) string {
	return boundedName(volume, volume+"/"+guest+"/att") // always hashed: one per (volume, guest)
}

// boundedName lowercases s to a DNS label and, when it is too long or must be
// unique per key, cuts it and appends a hash of key.
func boundedName(s, key string) string {
	s = dnsLabel(s)
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])[:10]
	if len(s) > maxName-11 {
		s = strings.TrimRight(s[:maxName-11], "-")
	}
	return s + "-" + h
}

func dnsLabel(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
