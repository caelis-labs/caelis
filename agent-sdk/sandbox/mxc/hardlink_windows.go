//go:build windows

package mxc

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	findFirstFileName = windows.NewLazySystemDLL("kernel32.dll").NewProc("FindFirstFileNameW")
	findNextFileName  = windows.NewLazySystemDLL("kernel32.dll").NewProc("FindNextFileNameW")
)

// protectedAliases also protects existing names of explicit read-only files and
// core Git metadata. ProcessContainer still enforces paths, so the enumeration
// cannot cover aliases created after the policy is prepared.
func protectedAliases(paths, writableRoots []string) []string {
	if len(writableRoots) == 0 {
		return nil
	}
	roots := pathVariants(writableRoots...)
	var aliases []string
	for _, path := range paths {
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() {
			aliases = append(aliases, fileAliases(path, info, roots)...)
		}
		if info.IsDir() && (strings.EqualFold(filepath.Base(path), ".git") || isGitDirectory(path)) {
			for _, name := range []string{"HEAD", "index", "config", "config.worktree", "packed-refs", "commondir", "gitdir"} {
				entry := filepath.Join(path, name)
				if info, err := os.Stat(entry); err == nil && info.Mode().IsRegular() {
					aliases = append(aliases, fileAliases(entry, info, roots)...)
				}
			}
		}
	}
	return pathVariants(aliases...)
}

func isGitDirectory(path string) bool {
	info, err := os.Stat(filepath.Join(path, "HEAD"))
	return err == nil && info.Mode().IsRegular()
}

func fileAliases(path string, info os.FileInfo, writableRoots []string) []string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil
	}
	name, err := windows.UTF16PtrFromString(resolved)
	if err != nil {
		return nil
	}
	var volume [windows.MAX_PATH]uint16
	if windows.GetVolumePathName(name, &volume[0], uint32(len(volume))) != nil {
		return nil
	}
	var flags uint32
	if windows.GetVolumeInformation(&volume[0], nil, 0, nil, nil, &flags, nil, 0) != nil || flags&windows.FILE_SUPPORTS_HARD_LINKS == 0 {
		return nil
	}
	var buffer [32768]uint16
	length := uint32(len(buffer))
	handle, _, _ := findFirstFileName.Call(uintptr(unsafe.Pointer(name)), 0, uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buffer[0])))
	if handle == uintptr(windows.InvalidHandle) {
		return nil
	}
	defer windows.FindClose(windows.Handle(handle))
	var aliases []string
	for range 1024 {
		name := strings.TrimLeft(windows.UTF16ToString(buffer[:]), `\`)
		if filepath.IsLocal(name) {
			candidate := filepath.Join(windows.UTF16ToString(volume[:]), name)
			for _, root := range writableRoots {
				if within(root, candidate) && !strings.EqualFold(resolved, candidate) {
					if alias, err := os.Stat(candidate); err == nil && os.SameFile(info, alias) {
						aliases = append(aliases, candidate)
					}
					break
				}
			}
		}
		length = uint32(len(buffer))
		ok, _, _ := findNextFileName.Call(handle, uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buffer[0])))
		if ok == 0 {
			break
		}
	}
	return aliases
}
