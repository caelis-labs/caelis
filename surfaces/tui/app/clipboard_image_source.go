package tuiapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/caelis-labs/caelis/control/appserver"
)

// A probe may read selection metadata and a file reference, never pixels.
// A paste takes its own snapshot, independent of the last probe.
type clipboardImage struct {
	key  string
	path string
	data []byte
}

// A nil callback probes metadata only. Explicit reads can announce the
// selection before returning its bytes, without a second clipboard lookup.
type clipboardImageReader func(context.Context, func(string)) (clipboardImage, error)

func readClipboardImage(ctx context.Context, recognized func(string)) (clipboardImage, error) {
	switch {
	case clipboardGOOS == "windows":
		return readNativeWindowsImage(ctx, recognized)
	case isWSL():
		return readWSLClipboardImage(ctx, recognized)
	case clipboardGOOS == "darwin":
		return readMacClipboardImage(ctx, recognized, "")
	case clipboardGOOS == "linux":
		return readLinuxClipboardImage(ctx, recognized)
	default:
		return clipboardImage{}, errors.New("clipboard unavailable")
	}
}

func parseClipboardOutput(out []byte) (clipboardImage, error) {
	if len(out) == 0 {
		return clipboardImage{}, nil
	}
	key, rest, ok := bytes.Cut(out, []byte("\n"))
	kind, data, valid := bytes.Cut(rest, []byte("\n"))
	if !ok || !valid || len(key) == 0 {
		return clipboardImage{}, errClipboardImageRead
	}
	switch string(kind) {
	case "url":
		return clipboardFileURL(string(key), string(data)), nil
	case "file":
		return windowsClipboardFile(string(key), string(data)), nil
	case "image":
		return clipboardImage{key: string(key), data: data}, nil
	default:
		return clipboardImage{}, errClipboardImageRead
	}
}

// Only file-list formats reach this path. Never interpret plain text as a path.
func clipboardFileURL(key, raw string) clipboardImage {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "file" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return clipboardImage{}
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return clipboardImage{}
	}
	if !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.ContainsRune(u.Path, 0) {
		return clipboardImage{}
	}
	return clipboardFile(key, u.Path)
}

func windowsClipboardFile(key, path string) clipboardImage {
	// Validate the Windows path before wslpath can translate it. Reject
	// UNC hosts, device paths, drive-relative paths and alternate streams.
	if len(path) < 3 || path[1] != ':' || (path[2] != '\\' && path[2] != '/') {
		return clipboardImage{}
	}
	drive := path[0] | 0x20
	if drive < 'a' || drive > 'z' || strings.ContainsAny(path[2:], ":\x00\r\n") {
		return clipboardImage{}
	}
	return clipboardFile(key, path)
}

func clipboardFile(key, path string) clipboardImage {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".jfif", ".gif", ".webp", ".tiff", ".tif", ".bmp":
		return clipboardImage{key: key, path: path}
	}
	return clipboardImage{}
}

var errClipboardImageRead = errors.New("cannot read image, copy it again as PNG")

func (src clipboardImage) attach(ctx context.Context) ([]string, string, error) {
	if src.key == "" {
		return nil, "", nil
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if src.path != "" {
		data, err := readClipboardFile(src.path)
		if err != nil {
			return nil, "", err
		}
		src.data = data
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(src.data) == 0 {
		return nil, "", errClipboardImageRead
	}
	return writeClipboardImageBytes(src.data)
}

func readClipboardFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errClipboardImageRead
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errClipboardImageRead
	}
	if info.Size() > appserver.MaxPromptImageBytes {
		return nil, errClipboardImageResourceLimit
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errClipboardImageRead
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, appserver.MaxPromptImageBytes+1))
	if err != nil {
		return nil, errClipboardImageRead
	}
	if len(data) > appserver.MaxPromptImageBytes {
		return nil, errClipboardImageResourceLimit
	}
	return data, nil
}
