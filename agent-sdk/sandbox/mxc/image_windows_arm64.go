//go:build caelis_mxc

package mxc

import _ "embed"

//go:embed generated/mxc_arm64.dll
var libraryImage []byte

//go:embed generated/LICENSE.md
var libraryLicense []byte
