package appserver

import (
	"github.com/caelis-labs/caelis/control/sessionprofile"
)

// SessionResourceContent transfers verified immutable bytes, never a local path.
type SessionResourceContent struct {
	Resource sessionprofile.Resource `json:"resource"`
	Data     []byte                  `json:"data"`
}
