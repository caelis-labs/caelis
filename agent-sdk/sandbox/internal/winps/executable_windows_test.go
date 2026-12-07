package winps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindPowerShell7(t *testing.T) {
	workspace := t.TempDir()
	t.Chdir(workspace)
	cwd, err := os.Stat(workspace)
	if err != nil {
		t.Fatal(err)
	}
	programFiles := t.TempDir()
	bin := filepath.Join(t.TempDir(), "bin with spaces")
	standard := filepath.Join(programFiles, "PowerShell", "7", "pwsh.exe")
	onPath := filepath.Join(bin, "pwsh.exe")
	store := t.TempDir()
	dotNet11 := t.TempDir()
	for _, path := range []string{
		standard, onPath, filepath.Join(workspace, "pwsh.exe"), filepath.Join(workspace, "bin", "pwsh.exe"),
		filepath.Join(store, "pwsh.exe"), filepath.Join(store, "AppxManifest.xml"),
		filepath.Join(dotNet11, "pwsh.exe"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for dir, tfm := range map[string]string{dotNet11: "net11.0", bin: "net10.0"} {
		config := `{"runtimeOptions":{"tfm":"` + tfm + `"}}`
		if err := os.WriteFile(filepath.Join(dir, "pwsh.runtimeconfig.json"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	localEntries := strings.Join([]string{"", ".", "bin", workspace}, ";")
	for _, tc := range []struct {
		name, programFiles, path, want string
	}{
		{"standard installation", programFiles, localEntries + `;"` + bin + `"`, standard},
		{"absolute host path", "", localEntries + `;"` + bin + `"`, onPath},
		{"ignore workspace entries", "", localEntries, ""},
		{"ignore Store installation", "", store + ";" + bin, onPath},
		{"prefer compatible runtime", "", dotNet11 + ";" + bin, onPath},
		{"ignore .NET 11 installation", "", dotNet11, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := findPowerShell7(tc.programFiles, tc.path, cwd); got != tc.want {
				t.Fatalf("selected %q, want %q", got, tc.want)
			}
		})
	}
}
