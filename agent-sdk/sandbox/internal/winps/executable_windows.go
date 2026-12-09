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
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
)

// Executable selects an absolute PowerShell path outside the supplied working trees.
func Executable(workdirs ...string) (string, error) {
	// The restricted-token backend cannot open the .NET 11 pipes used for native output redirection.
	return executable(10, workdirs...)
}

// ProcessContainerExecutable selects a standalone interpreter for MXC.
func ProcessContainerExecutable(workdirs ...string) (string, error) {
	return executable(0, workdirs...)
}

func executable(maxRuntime int, workdirs ...string) (string, error) {
	programFiles, _ := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, windows.KF_FLAG_DEFAULT)
	cwd, _ := os.Stat(".")
	if path := findPowerShell7(programFiles, os.Getenv("PATH"), cwd, maxRuntime, workdirs...); path != "" {
		return path, nil
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return "", fmt.Errorf("locate system Windows PowerShell: %w", err)
	}
	return filepath.Join(systemDir, `WindowsPowerShell\v1.0\powershell.exe`), nil
}

// CommandContext builds a command for the selected interpreter.
func CommandContext(ctx context.Context, command string, opts Options, workdirs ...string) *exec.Cmd {
	path, err := Executable(workdirs...)
	if err != nil {
		return &exec.Cmd{Err: err}
	}
	return exec.CommandContext(ctx, path, Args(command, opts)...)
}

func findPowerShell7(programFiles, hostPath string, cwd os.FileInfo, maxRuntime int, workdirs ...string) string {
	var excluded []string
	for _, dir := range workdirs {
		if dir == "" {
			continue
		}
		absolute, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		excluded = append(excluded, absolute)
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil && !strings.EqualFold(absolute, resolved) {
			excluded = append(excluded, resolved)
		}
	}
	var candidates []string
	if filepath.IsAbs(programFiles) {
		candidates = append(candidates, filepath.Join(programFiles, "PowerShell", "7"))
	}
	// Search absolute Host PATH entries without the Windows implicit current
	// directory search or any paths supplied in the command environment.
	candidates = append(candidates, filepath.SplitList(hostPath)...)
	for _, dir := range candidates {
		if !filepath.IsAbs(dir) || insideWorkingTree(dir, excluded) {
			continue
		}
		path, err := filepath.EvalSymlinks(filepath.Join(dir, "pwsh.exe"))
		if err != nil || insideWorkingTree(path, excluded) || !strings.EqualFold(filepath.Base(path), "pwsh.exe") {
			continue
		}
		if info, err := os.Stat(filepath.Dir(path)); err == nil && cwd != nil && os.SameFile(cwd, info) {
			continue
		}
		if compatiblePowerShell(path, maxRuntime) {
			return path
		}
	}
	return ""
}

func insideWorkingTree(path string, roots []string) bool {
	for _, root := range roots {
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

func compatiblePowerShell(path string, maxRuntime int) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	// Store activation can start descendants outside the sandbox Job, including
	// when launched through the real executable in the MSIX installation.
	dir := filepath.Dir(path)
	_, err = os.Stat(filepath.Join(dir, "AppxManifest.xml"))
	if !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return hasCompatibleRuntimeConfig(dir, maxRuntime)
}

var powerShellTFM = regexp.MustCompile(`^net(?:coreapp)?([0-9]+)\.[0-9]+$`)

func hasCompatibleRuntimeConfig(dir string, maxRuntime int) bool {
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
	parts := powerShellTFM.FindStringSubmatch(config.RuntimeOptions.TFM)
	if parts == nil {
		return false
	}
	version, err := strconv.Atoi(parts[1])
	return err == nil && version >= 3 && (maxRuntime == 0 || version <= maxRuntime)
}
