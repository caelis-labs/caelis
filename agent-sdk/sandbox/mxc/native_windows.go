//go:build windows

package mxc

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	helperArgument = "--internal-mxc"
	payloadPrefix  = "CAELIS_MXC_REQUEST_"
	payloadChunk   = 4096
	payloadLimit   = 1 << 20
)

type nativeBackend struct {
	Backend      string   `json:"backend"`
	Capabilities []string `json:"capabilities"`
}

type receipt struct {
	ExitCode int    `json:"exit_code"`
	Error    string `json:"error,omitempty"`
}

// RunHelper dispatches the private, pinned MXC launch protocol from the host executable.
func RunHelper(args []string) (int, bool) {
	if len(args) == 0 || args[0] != helperArgument {
		return 0, false
	}
	if len(args) != 4 || (args[1] != "probe" && args[1] != "run") || !filepath.IsAbs(args[2]) {
		return 2, true
	}
	result := receipt{ExitCode: -1}
	if err := withNative(args[2], func(dll windows.Handle) error {
		if args[1] == "probe" {
			return probeNative(dll)
		}
		var err error
		result.ExitCode, err = runNative(dll)
		return err
	}); err != nil {
		if args[1] == "probe" {
			fmt.Fprintln(os.Stderr, err)
			return 1, true
		}
		result.Error = err.Error()
	}
	if args[1] == "run" {
		raw, _ := json.Marshal(result)
		if !filepath.IsAbs(args[3]) || os.WriteFile(args[3], raw, 0o600) != nil {
			return 2, true
		}
	}
	return 0, true
}

func withNative(path string, action func(windows.Handle) error) error {
	if err := verifyLibrary(path); err != nil {
		return err
	}
	dll, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	if err != nil {
		return fmt.Errorf("load MXC SDK: %w", err)
	}
	defer func() { _ = windows.FreeLibrary(dll) }()
	return action(dll)
}

func probeNative(dll windows.Handle) error {
	available, err := windows.GetProcAddress(dll, "mxc_available_backends_json")
	if err != nil {
		return err
	}
	free, err := windows.GetProcAddress(dll, "mxc_string_free")
	if err != nil {
		return err
	}
	ptr, _, _ := syscall.SyscallN(available)
	if ptr == 0 {
		return fmt.Errorf("MXC SDK did not return PSEC support")
	}
	defer func() { _, _, _ = syscall.SyscallN(free, ptr) }()
	// The pinned SDK returns an owned, NUL-terminated UTF-8 string.
	length, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("lstrlenA").Call(ptr)
	if length == 0 || length > 65536 {
		return fmt.Errorf("invalid MXC discovery response")
	}
	data := make([]byte, length)
	if err := windows.ReadProcessMemory(windows.CurrentProcess(), ptr, &data[0], length, nil); err != nil {
		return err
	}
	_, err = os.Stdout.Write(data)
	return err
}

func runNative(dll windows.Handle) (int, error) {
	spawn, err := windows.GetProcAddress(dll, "mxc_spawn_extended_json")
	if err != nil {
		return -1, err
	}
	wait, err := windows.GetProcAddress(dll, "mxc_sandbox_wait")
	if err != nil {
		return -1, err
	}
	free, err := windows.GetProcAddress(dll, "mxc_sandbox_free")
	if err != nil {
		return -1, err
	}
	request, err := readPayload()
	if err != nil {
		return -1, err
	}
	data, err := windows.BytePtrFromString(request)
	if err != nil {
		return -1, err
	}
	var handle uintptr
	// The Windows helper already owns the inherited pipes or ConPTY.
	const inheritStdio = 1
	status, _, _ := syscall.SyscallN(spawn, uintptr(unsafe.Pointer(data)), 0, inheritStdio, uintptr(unsafe.Pointer(&handle)), 0)
	runtime.KeepAlive(data)
	if int32(status) != 0 || handle == 0 {
		return -1, fmt.Errorf("MXC could not start ProcessContainer (status %d)", int32(status))
	}
	defer func() { _, _, _ = syscall.SyscallN(free, handle) }()
	var exit, timedOut int32
	status, _, _ = syscall.SyscallN(wait, handle, uintptr(unsafe.Pointer(&exit)), uintptr(unsafe.Pointer(&timedOut)))
	if int32(status) != 0 || timedOut != 0 {
		return -1, fmt.Errorf("MXC did not report a command exit (status %d)", int32(status))
	}
	return int(uint32(exit)), nil
}

func readPayload() (string, error) {
	count, err := strconv.Atoi(os.Getenv(payloadPrefix + "COUNT"))
	if err != nil || count < 1 || count > payloadLimit/payloadChunk {
		return "", fmt.Errorf("invalid MXC request length")
	}
	_ = os.Unsetenv(payloadPrefix + "COUNT")
	var payload strings.Builder
	for i := range count {
		key := payloadPrefix + strconv.Itoa(i)
		chunk, present := os.LookupEnv(key)
		_ = os.Unsetenv(key)
		if !present || len(chunk) == 0 || len(chunk) > payloadChunk {
			return "", fmt.Errorf("incomplete MXC request")
		}
		payload.WriteString(chunk)
	}
	data, err := base64.StdEncoding.DecodeString(payload.String())
	if err != nil {
		return "", fmt.Errorf("invalid MXC request encoding")
	}
	return string(data), nil
}
