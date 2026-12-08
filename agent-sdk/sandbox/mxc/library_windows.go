//go:build windows

package mxc

import (
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
)

//go:embed package.json
var nativePackage []byte

// These hashes pin the native ABI as well as the helper's executable code.
func verifyLibrary(path string) error {
	var manifest struct {
		Libraries map[string]struct{ SHA256 string } `json:"libraries"`
	}
	if err := json.Unmarshal(nativePackage, &manifest); err != nil {
		return err
	}
	want := manifest.Libraries[runtime.GOARCH].SHA256
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read pinned MXC SDK: %w", err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != want {
		return fmt.Errorf("MXC SDK integrity check failed")
	}
	return nil
}
