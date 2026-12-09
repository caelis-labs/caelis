package gatewayapp

import (
	"testing"

	"github.com/caelis-labs/caelis/agent-sdk/errorcode"
	"github.com/caelis-labs/caelis/agent-sdk/sandbox"
	"github.com/caelis-labs/caelis/internal/workspaceidentity"
)

type unavailableProfileFileSystem struct{ sandbox.Runtime }

func (unavailableProfileFileSystem) FileSystem() sandbox.FileSystem                       { return nil }
func (unavailableProfileFileSystem) FileSystemFor(sandbox.Constraints) sandbox.FileSystem { return nil }

func TestSessionBoundFileSystemReportsUnavailablePolicy(t *testing.T) {
	cwd, err := workspaceidentity.CanonicalDirectory(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := applicationExecutionRuntime{Runtime: unavailableProfileFileSystem{}, cwd: cwd}
	for _, fs := range []sandbox.FileSystem{r.FileSystem(), r.FileSystemFor(sandbox.Constraints{})} {
		if _, err := fs.ReadFile("fixture"); !errorcode.Is(err, errorcode.Unavailable) {
			t.Fatalf("read with unavailable policy = %v", err)
		}
		if err := fs.WriteFile("fixture", []byte("fixture"), 0o600); !errorcode.Is(err, errorcode.Unavailable) {
			t.Fatalf("write with unavailable policy = %v", err)
		}
		if _, err := fs.Getwd(); !errorcode.Is(err, errorcode.Unavailable) {
			t.Fatalf("getcwd with unavailable policy = %v", err)
		}
	}
}
