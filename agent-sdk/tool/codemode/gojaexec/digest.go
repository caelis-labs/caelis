package gojaexec

import (
	"crypto/sha256"
	"encoding/hex"
	"reflect"

	"github.com/dop251/goja"
)

const maxDigestBytes = 1 << 20

// The trusted bootstrap passes a primitive string or a typed view with a
// checked length. A detached view reports zero length.
func digestSHA256(vm *goja.Runtime, value goja.Value, length int64) goja.Value {
	var data []byte
	switch input := value.(type) {
	case goja.String:
		data = []byte(input.String())
	case *goja.Object:
		if input.ExportType() != reflect.TypeFor[[]byte]() {
			panic(vm.NewTypeError("runtime.sha256 expects an unsigned byte view"))
		}
		if length != 0 {
			data = input.Export().([]byte)
		}
	default:
		panic(vm.NewTypeError("runtime.sha256 expects a string or byte array"))
	}
	if len(data) > maxDigestBytes {
		panic(vm.NewTypeError("runtime.sha256 input exceeds 1 MiB"))
	}
	sum := sha256.Sum256(data)
	return vm.ToValue(hex.EncodeToString(sum[:]))
}
