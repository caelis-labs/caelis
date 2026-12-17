package tuiapp

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"
	"unicode/utf16"
	"unsafe"
)

// Exercise real GDI conversion without changing the user's clipboard.
func TestNativeClipboardBitmap(t *testing.T) {
	pixels := []byte{0, 0, 255, 0, 255, 0, 0, 0}
	handle, _, err := clipboardGDI.NewProc("CreateBitmap").Call(2, 1, 1, 32, uintptr(unsafe.Pointer(&pixels[0])))
	if handle == 0 {
		t.Fatal(err)
	}
	defer func() { _, _, _ = clipboardGDI.NewProc("DeleteObject").Call(handle) }()
	got, err := readWindowsBitmap(handle)
	if err != nil {
		t.Fatal(err)
	}
	if got.NRGBAAt(0, 0) != (color.NRGBA{R: 255, A: 255}) || got.NRGBAAt(1, 0) != (color.NRGBA{B: 255, A: 255}) {
		t.Fatalf("unexpected pixels %v", got.Pix)
	}
}

func TestWindowsClipboardCancelledBeforeOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readNativeWindowsImage(ctx, func(string) {}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := readWindowsClipboardText(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// A registered PNG is stored in a moveable global allocation which may be
// larger than its payload. Exercise that ABI without opening a user's clipboard.
func TestWindowsClipboardPNGAllocation(t *testing.T) {
	pixel := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	pixel.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 128})
	var raw bytes.Buffer
	if err := png.Encode(&raw, pixel); err != nil {
		t.Fatal(err)
	}
	handle, _, err := windowsGlobalAllocProc.Call(windowsGlobalMoveable|windowsGlobalZeroInit, uintptr(raw.Len()+17))
	if handle == 0 {
		t.Fatal(err)
	}
	defer func() { _, _, _ = windowsGlobalFreeProc.Call(handle) }()
	ptr, _, err := windowsGlobalLockProc.Call(handle)
	if ptr == 0 {
		t.Fatal(err)
	}
	_, _, _ = windowsRtlMoveMemoryProc.Call(ptr, uintptr(unsafe.Pointer(&raw.Bytes()[0])), uintptr(raw.Len()))
	_, _, _ = windowsGlobalUnlockProc.Call(handle)
	data, err := copyWindowsClipboardData(handle)
	if err != nil || len(data) < raw.Len()+17 {
		t.Fatalf("copy failed: bytes=%d err=%v", len(data), err)
	}
	payload, err := encodeWindowsClipboardImage(t.Context(), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	paths, path, err := writeClipboardImageBytes(payload)
	if err != nil || len(paths) != 1 || paths[0] != path {
		t.Fatalf("paste failed: %v", err)
	}
	defer os.Remove(path)
	body, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(body, raw.Bytes()) {
		t.Fatalf("PNG changed or leaked padding: %v", err)
	}
	if _, err := encodeWindowsClipboardImage(t.Context(), data[:raw.Len()-1], nil); err == nil {
		t.Fatal("truncated PNG accepted")
	}
}

func TestWindowsClipboardScalesBeforeWriting(t *testing.T) {
	bitmap := image.NewNRGBA(image.Rect(0, 0, 4096, 2))
	payload, err := encodeWindowsClipboardImage(t.Context(), nil, bitmap)
	if err != nil {
		t.Fatal(err)
	}
	_, path, err := writeClipboardImageBytes(payload)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != clipboardImageMaxLongEdge || cfg.Height != 1 {
		t.Fatalf("dimensions=%dx%d, err=%v", cfg.Width, cfg.Height, err)
	}
}

// Exercise shell32 with a synthetic Unicode DROPFILES allocation. The test
// never opens the system clipboard or transfers ownership to the shell.
func TestWindowsClipboardFileDrop(t *testing.T) {
	for _, tc := range []struct{ paths, want string }{
		{"C:\\测试 a.PNG", "C:\\测试 a.PNG"},
		{"C:\\a.png\x00C:\\b.png", ""},
		{"C:\\notes.txt", ""},
		{"\\\\server\\share\\a.png", ""},
	} {
		words := append([]uint16{20, 0, 0, 0, 0, 0, 0, 0, 1, 0}, utf16.Encode([]rune(tc.paths+"\x00\x00"))...)
		size := uintptr(2 * len(words))
		handle, _, err := windowsGlobalAllocProc.Call(windowsGlobalMoveable|windowsGlobalZeroInit, size)
		if handle == 0 {
			t.Fatal(err)
		}
		defer func() { _, _, _ = windowsGlobalFreeProc.Call(handle) }()
		ptr, _, err := windowsGlobalLockProc.Call(handle)
		if ptr == 0 {
			t.Fatal(err)
		}
		_, _, _ = windowsRtlMoveMemoryProc.Call(ptr, uintptr(unsafe.Pointer(&words[0])), size)
		_, _, _ = windowsGlobalUnlockProc.Call(handle)
		if got := windowsDroppedImage(handle); got.path != tc.want {
			t.Errorf("path=%q want %q", got.path, tc.want)
		}
	}
}
