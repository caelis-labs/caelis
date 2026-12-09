//go:build windows

package mxc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	optionalReadBudget = 150 * time.Millisecond
	driveLetters       = 26
)

var (
	volumeReadProbes      = &readPathProbes{limit: driveLetters, resolve: checkLocalVolume}
	environmentReadProbes = &readPathProbes{limit: 32, resolve: checkEnvironmentPath}
)

// Windows path lookups can block in a filesystem driver. Share in-flight
// lookups across commands and reserve slots for volumes and environment paths
// independently. A stuck lookup retains its slot until the OS returns.
type readPathProbes struct {
	limit   int
	resolve func(string) []string
	mu      sync.Mutex
	active  map[string]*readPathProbe
	changed chan struct{}
}

type readPathProbe struct {
	done    chan struct{}
	started time.Time
	paths   []string
}

func (p *readPathProbes) start(ctx context.Context, paths []string) []*readPathProbe {
	var pending []*readPathProbe
	for _, path := range paths {
		probe := p.enqueue(ctx, path)
		if probe == nil {
			break
		}
		if time.Since(probe.started) < optionalReadBudget {
			pending = append(pending, probe)
		}
	}
	return pending
}

func (p *readPathProbes) enqueue(ctx context.Context, path string) *readPathProbe {
	key := strings.ToLower(path)
	for ctx.Err() == nil {
		p.mu.Lock()
		if probe := p.active[key]; probe != nil {
			p.mu.Unlock()
			return probe
		}
		if len(p.active) < p.limit {
			if p.active == nil {
				p.active = make(map[string]*readPathProbe)
			}
			probe := &readPathProbe{done: make(chan struct{}), started: time.Now()}
			p.active[key] = probe
			p.mu.Unlock()
			go p.finish(path, key, probe)
			return probe
		}
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

func (p *readPathProbes) finish(path, key string, probe *readPathProbe) {
	paths := p.resolve(path)
	if time.Since(probe.started) <= optionalReadBudget {
		probe.paths = paths
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.active, key)
	close(probe.done)
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func commandReadGrants(ctx context.Context, fs *filesystemRequest, volumes, environment []string) {
	ctx, cancel := context.WithTimeout(ctx, optionalReadBudget)
	defer cancel()
	var inherited []string
	for _, path := range environment {
		path = filepath.Clean(strings.TrimSpace(path))
		if filepath.IsAbs(path) && filepath.Dir(path) != path && !readGrantOverlaps(path, fs.ReadWrite, fs.Denied) {
			inherited = append(inherited, path)
		}
	}
	volumeProbes := volumeReadProbes.start(ctx, volumes)
	environmentProbes := environmentReadProbes.start(ctx, inherited)
	waitForReadPaths(ctx, volumeProbes)
	waitForReadPaths(ctx, environmentProbes)
	fs.ReadOnly = append(fs.ReadOnly, outsideDenied(readyReadPaths(volumeProbes), fs.Denied)...)
	for _, path := range readyReadPaths(environmentProbes) {
		if filepath.Dir(path) != path && !readGrantOverlaps(path, fs.ReadWrite, fs.Denied) && !slices.ContainsFunc(fs.ReadOnly, func(root string) bool {
			return within(root, path)
		}) {
			fs.ReadOnly = append(fs.ReadOnly, path)
		}
	}
}

func waitForReadPaths(ctx context.Context, pending []*readPathProbe) {
	for _, probe := range pending {
		select {
		case <-probe.done:
		case <-ctx.Done():
			return
		}
	}
}

func readyReadPaths(pending []*readPathProbe) []string {
	var paths []string
	for _, probe := range pending {
		select {
		case <-probe.done:
			paths = append(paths, probe.paths...)
		default:
		}
	}
	return paths
}

func logicalDriveRoots() []string {
	// GetLogicalDrives reads the drive-letter namespace without opening roots.
	drives, err := windows.GetLogicalDrives()
	if err != nil {
		return nil
	}
	var roots []string
	for letter := range driveLetters {
		if drives&(1<<letter) != 0 {
			roots = append(roots, string(rune('A'+letter))+`:\`)
		}
	}
	return roots
}

func checkLocalVolume(path string) []string {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil
	}
	switch windows.GetDriveType(name) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK, windows.DRIVE_CDROM:
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			return []string{path}
		}
	}
	return nil
}

func checkEnvironmentPath(path string) []string {
	if _, err := os.Stat(path); err != nil && !errors.Is(err, os.ErrPermission) {
		return nil
	}
	return pathVariants(path)
}
