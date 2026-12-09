package winps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindPowerShell7(t *testing.T) {
	workspace := t.TempDir()
	processDir := t.TempDir()
	t.Chdir(processDir)
	cwd, err := os.Stat(processDir)
	if err != nil {
		t.Fatal(err)
	}
	programFiles := t.TempDir()
	bin := filepath.Join(t.TempDir(), "bin with spaces")
	standard := filepath.Join(programFiles, "PowerShell", "7", "pwsh.exe")
	onPath := filepath.Join(bin, "pwsh.exe")
	store := t.TempDir()
	dotNet11 := t.TempDir()
	shim := t.TempDir()
	invalid := t.TempDir()
	nested := filepath.Join(workspace, "bin")
	for _, path := range []string{
		standard, onPath, filepath.Join(workspace, "pwsh.exe"), filepath.Join(nested, "pwsh.exe"), filepath.Join(processDir, "pwsh.exe"),
		filepath.Join(store, "pwsh.exe"), filepath.Join(store, "AppxManifest.xml"),
		filepath.Join(dotNet11, "pwsh.exe"), filepath.Join(shim, "pwsh.exe"), filepath.Join(invalid, "pwsh.exe"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for dir, tfm := range map[string]string{
		dotNet11: "net11.0", bin: "net10.0", filepath.Dir(standard): "net10.0", store: "net10.0",
		workspace: "net10.0", nested: "net10.0", processDir: "net10.0", invalid: "invalid10.0",
	} {
		config := `{"runtimeOptions":{"tfm":"` + tfm + `"}}`
		if err := os.WriteFile(filepath.Join(dir, "pwsh.runtimeconfig.json"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	localEntries := strings.Join([]string{"", ".", "bin", processDir, workspace, nested}, ";")
	for _, tc := range []struct {
		name, programFiles, path, want string
	}{
		{"standard installation", programFiles, localEntries + `;"` + bin + `"`, standard},
		{"absolute host path", "", localEntries + `;"` + bin + `"`, onPath},
		{"ignore workspace entries", "", localEntries, ""},
		{"ignore Store installation", "", store + ";" + bin, onPath},
		{"prefer compatible runtime", "", dotNet11 + ";" + bin, onPath},
		{"ignore .NET 11 installation", "", dotNet11, ""},
		{"require valid runtime metadata", "", strings.Join([]string{shim, invalid, bin}, ";"), onPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := findPowerShell7(tc.programFiles, tc.path, cwd, 10, workspace); !samePowerShellTestFile(got, tc.want) {
				t.Fatalf("selected %q, want %q", got, tc.want)
			}
		})
	}
	if got := findPowerShell7("", store+";"+dotNet11, cwd, 0, workspace); !samePowerShellTestFile(got, filepath.Join(dotNet11, "pwsh.exe")) {
		t.Fatalf("MXC selected %q for .NET 11", got)
	}
}

func samePowerShellTestFile(got, want string) bool {
	if got == "" || want == "" {
		return got == want
	}
	actual, err := os.Stat(got)
	if err != nil {
		return false
	}
	expected, err := os.Stat(want)
	return err == nil && os.SameFile(actual, expected)
}
