//go:build windows

package mxc

import (
	"errors"
	"fmt"
	"io/fs"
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

const protectedAliasWalkLimit = 8192

// protectedAliases protects existing writable names of read-only file objects.
// A path policy alone is insufficient when names share one file object. If the
// bounded scan cannot prove coverage, return the names already verified and
// a diagnostic. This is supplemental coverage, not an MXC admission check.
func protectedAliases(paths, writableRoots []string) ([]string, error) {
	roots := pathVariants(writableRoots...)
	if len(roots) == 0 {
		return nil, nil
	}
	var aliases []string
	var incomplete error
	// Retain one diagnostic, not one error per entry in a large directory.
	note := func(err error) {
		if incomplete == nil {
			incomplete = err
		}
	}
	seen := make(map[string]bool)
	for _, path := range paths {
		sameVolume := false
		for _, root := range roots {
			sameVolume = sameVolume || strings.EqualFold(filepath.VolumeName(path), filepath.VolumeName(root))
		}
		if !sameVolume {
			continue
		}
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			note(err)
			continue
		}
		err := filepath.WalkDir(path, func(entry string, d fs.DirEntry, err error) error {
			if err != nil {
				note(err)
				return nil
			}
			key := strings.ToLower(entry)
			if seen[key] {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if len(seen) >= protectedAliasWalkLimit {
				return errors.New("read-only file identity scan exceeded its workspace limit")
			}
			seen[key] = true
			name, err := windows.UTF16PtrFromString(entry)
			if err == nil {
				var attrs uint32
				attrs, err = windows.GetFileAttributes(name)
				if err == nil && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
					err = errors.New("cannot prove read-only file identity across a reparse point")
				}
			}
			if err != nil {
				note(err)
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			matched, err := fileAliases(entry, roots)
			aliases = append(aliases, matched...)
			if err != nil {
				note(err)
			}
			return nil
		})
		if err != nil {
			return pathVariants(aliases...), err
		}
	}
	return pathVariants(aliases...), incomplete
}

func fileAliases(path string, writableRoots []string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
		return nil, err
	}
	if info.NumberOfLinks <= 1 {
		return nil, nil
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(resolved)
	if err != nil {
		return nil, err
	}
	var volume [windows.MAX_PATH]uint16
	if err := windows.GetVolumePathName(name, &volume[0], uint32(len(volume))); err != nil {
		return nil, err
	}
	var buffer [32768]uint16
	length := uint32(len(buffer))
	handle, _, err := findFirstFileName.Call(uintptr(unsafe.Pointer(name)), 0, uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buffer[0])))
	if handle == uintptr(windows.InvalidHandle) {
		return nil, err
	}
	defer windows.FindClose(windows.Handle(handle))

	var aliases []string
	for count := uint32(1); count <= info.NumberOfLinks && count <= 1024; count++ {
		relative := strings.TrimLeft(windows.UTF16ToString(buffer[:]), `\`)
		if !filepath.IsLocal(relative) {
			return nil, errors.New("invalid file identity alias")
		}
		candidate := filepath.Join(windows.UTF16ToString(volume[:]), relative)
		for _, root := range writableRoots {
			if within(root, candidate) {
				aliases = append(aliases, candidate)
				break
			}
		}
		length = uint32(len(buffer))
		ok, _, err := findNextFileName.Call(handle, uintptr(unsafe.Pointer(&length)), uintptr(unsafe.Pointer(&buffer[0])))
		if ok == 0 {
			if errors.Is(err, windows.ERROR_HANDLE_EOF) && count == info.NumberOfLinks {
				return aliases, nil
			}
			return nil, fmt.Errorf("cannot verify all %d file names: %w", info.NumberOfLinks, err)
		}
	}
	return nil, errors.New("file identity aliases changed or exceeded the enumeration limit")
}
