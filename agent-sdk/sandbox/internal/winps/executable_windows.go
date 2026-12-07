package winps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

var selectedExecutable = sync.OnceValues(resolveExecutable)

// Executable returns the absolute PowerShell path selected for this process.
func Executable() (string, error) {
	return selectedExecutable()
}

// CommandContext builds a command for the selected interpreter.
func CommandContext(ctx context.Context, command string, opts Options) *exec.Cmd {
	path, err := Executable()
	if err != nil {
		return &exec.Cmd{Err: err}
	}
	return exec.CommandContext(ctx, path, Args(command, opts)...)
}

func resolveExecutable() (string, error) {
	programFiles, _ := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, windows.KF_FLAG_DEFAULT)
	cwd, _ := os.Stat(".")
	if path := findPowerShell7(programFiles, os.Getenv("PATH"), cwd); path != "" {
		return path, nil
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("locate system Windows PowerShell: %w", err)
	}
	return filepath.Join(systemDir, `WindowsPowerShell\v1.0\powershell.exe`), nil
}

func findPowerShell7(programFiles, hostPath string, cwd os.FileInfo) string {
	if filepath.IsAbs(programFiles) {
		path := filepath.Join(programFiles, "PowerShell", "7", "pwsh.exe")
		if compatiblePowerShell(path) {
			return path
		}
	}
	// Search absolute Host PATH entries without the Windows implicit current
	// directory search or any paths supplied in the command environment.
	for _, dir := range filepath.SplitList(hostPath) {
		if !filepath.IsAbs(dir) {
			continue
		}
		path := filepath.Join(dir, "pwsh.exe")
		if !compatiblePowerShell(path) {
			continue
		}
		if info, err := os.Stat(dir); err == nil && cwd != nil && os.SameFile(cwd, info) {
			continue
		}
		return path
	}
	return ""
}

func compatiblePowerShell(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	// Store activation can start descendants outside the sandbox Job, including
	// when launched through the real executable in the MSIX installation.
	dir := filepath.Dir(resolved)
	_, err = os.Stat(filepath.Join(dir, "AppxManifest.xml"))
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return !targetsDotNet11OrLater(dir)
}

// .NET 11 uses named pipes for native output redirection that the write-restricted
// token cannot open. Remove this check when redirected native commands work
// under that token.
func targetsDotNet11OrLater(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "pwsh.runtimeconfig.json"))
	if err != nil {
		return false
	}
	var config struct {
		RuntimeOptions struct {
			TFM string `json:"tfm"`
		} `json:"runtimeOptions"`
	}
	if json.Unmarshal(data, &config) != nil {
		return false
	}
	major, _, _ := strings.Cut(strings.TrimPrefix(config.RuntimeOptions.TFM, "net"), ".")
	version, err := strconv.Atoi(major)
	return err == nil && version >= 11
}
