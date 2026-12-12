package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiskFile(t *testing.T) {
	dir := t.TempDir()
	raw, img := filepath.Join(dir, "image.raw"), filepath.Join(dir, "disk.img")
	if got := diskFile(raw); got != raw {
		t.Errorf("neither exists: %q", got)
	}
	if err := os.WriteFile(img, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := diskFile(raw); got != img {
		t.Errorf("only disk.img: %q", got)
	}
	if err := os.WriteFile(raw, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := diskFile(raw); got != raw {
		t.Errorf("both: %q", got)
	}
	if got := diskFile("/dev/kubeswift-root"); got != "/dev/kubeswift-root" {
		t.Errorf("device: %q", got)
	}
}
