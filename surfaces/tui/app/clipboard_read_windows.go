package tuiapp

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsBitmap = 2 // CF_BITMAP, also synthesized from CF_DIB and CF_DIBV5.

var (
	clipboardUser            = windows.NewLazySystemDLL("user32.dll")
	clipboardGDI             = windows.NewLazySystemDLL("gdi32.dll")
	clipboardFormatAvailable = clipboardUser.NewProc("IsClipboardFormatAvailable")
	clipboardGetData         = clipboardUser.NewProc("GetClipboardData")
	clipboardGlobalSize      = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalSize")
)

func windowsPNGFormat() uintptr {
	name, _ := windows.UTF16PtrFromString("PNG")
	format, _, _ := clipboardUser.NewProc("RegisterClipboardFormatW").Call(uintptr(unsafe.Pointer(name)))
	return format
}

func windowsHasFormat(format uintptr) bool {
	if format == 0 {
		return false
	}
	ok, _, _ := clipboardFormatAvailable.Call(format)
	return ok != 0
}

const windowsFileDrop = 15 // CF_HDROP

func windowsClipboardKey() string {
	seq, _, _ := clipboardUser.NewProc("GetClipboardSequenceNumber").Call()
	return strconv.FormatUint(uint64(seq), 10)
}

// The HDROP is owned by the clipboard. Copy the single path while open,
// without calling DragFinish or opening the file.
func windowsDroppedImage(handle uintptr) clipboardImage {
	query := windows.NewLazySystemDLL("shell32.dll").NewProc("DragQueryFileW")
	count, _, _ := query.Call(handle, 0xffffffff, 0, 0)
	if count != 1 {
		return clipboardImage{}
	}
	n, _, _ := query.Call(handle, 0, 0, 0)
	if n == 0 || n > 32767 {
		return clipboardImage{}
	}
	path := make([]uint16, n+1)
	copied, _, _ := query.Call(handle, 0, uintptr(unsafe.Pointer(&path[0])), n+1)
	if copied != n {
		return clipboardImage{}
	}
	return windowsClipboardFile(windowsClipboardKey(), windows.UTF16ToString(path))
}

// A delayed-rendering clipboard owner can block GetClipboardData in user32.
// Let the draft cancel immediately and bound outstanding native reads to one.
// The caller may only use the copied bytes after a successful return.
var windowsClipboardReader = make(chan struct{}, 1)

func withWindowsClipboard(ctx context.Context, read func() error) error {
	select {
	case windowsClipboardReader <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-windowsClipboardReader }()
		done <- openWindowsClipboard(ctx, read)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	}
}

// Open and close on one thread. Copy clipboard-owned bytes before releasing
// the clipboard. Decoding, PNG compression and file I/O happen afterwards.
func openWindowsClipboard(ctx context.Context, read func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		runtime.LockOSThread()
		if ok, _, _ := windowsClipboardOpenProc.Call(0); ok != 0 {
			defer runtime.UnlockOSThread()
			defer func() { _, _, _ = windowsClipboardCloseProc.Call() }()
			return read()
		}
		runtime.UnlockOSThread()
		select {
		case <-ctx.Done():
			return errors.Join(errWindowsClipboardBusy, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func windowsClipboardBytes(format uintptr) ([]byte, error) {
	if !windowsHasFormat(format) {
		return nil, nil
	}
	handle, _, err := clipboardGetData.Call(format)
	if handle == 0 {
		return nil, windowsClipboardCallError("GetClipboardData", err)
	}
	return copyWindowsClipboardData(handle)
}

func copyWindowsClipboardData(handle uintptr) ([]byte, error) {
	size, _, err := clipboardGlobalSize.Call(handle)
	if size == 0 {
		return nil, windowsClipboardCallError("GlobalSize", err)
	}
	if size > clipboardMaxTransfer {
		return nil, errors.New("clipboard data exceeds the resource limit")
	}
	ptr, _, err := windowsGlobalLockProc.Call(handle)
	if ptr == 0 {
		return nil, windowsClipboardCallError("GlobalLock", err)
	}
	defer func() { _, _, _ = windowsGlobalUnlockProc.Call(handle) }()
	data := make([]byte, int(size))
	_, _, _ = windowsRtlMoveMemoryProc.Call(uintptr(unsafe.Pointer(&data[0])), ptr, size)
	return data, nil
}

func readWindowsClipboardText(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, clipboardCommandTimeout)
	defer cancel()
	var data []byte
	err := withWindowsClipboard(ctx, func() error {
		var err error
		data, err = windowsClipboardBytes(windowsClipboardUnicodeText)
		return err
	})
	if err != nil || len(data) < 2 {
		return "", err
	}
	units := unsafe.Slice((*uint16)(unsafe.Pointer(&data[0])), len(data)/2)
	return strings.TrimRight(windows.UTF16ToString(units), "\r\n"), nil
}

func readNativeWindowsImage(ctx context.Context, recognized func(string)) (clipboardImage, error) {
	ctx, cancel := context.WithTimeout(ctx, clipboardImageCommandTimeout)
	defer cancel()
	paste := recognized != nil
	var src clipboardImage
	var bitmap *image.NRGBA
	err := withWindowsClipboard(ctx, func() error {
		pngFormat := windowsPNGFormat()
		if !windowsHasFormat(pngFormat) && !windowsHasFormat(windowsBitmap) {
			if !windowsHasFormat(windowsFileDrop) {
				return nil
			}
			handle, _, err := clipboardGetData.Call(windowsFileDrop)
			if handle == 0 {
				return windowsClipboardCallError("GetClipboardData", err)
			}
			src = windowsDroppedImage(handle)
			return nil
		}
		src.key = windowsClipboardKey()
		if paste {
			recognized(src.key)
			var err error
			src.data, err = windowsClipboardBytes(pngFormat)
			if len(src.data) == 0 {
				if !windowsHasFormat(windowsBitmap) {
					return err
				}
				handle, _, callErr := clipboardGetData.Call(windowsBitmap)
				if handle == 0 {
					return windowsClipboardCallError("GetClipboardData", callErr)
				}
				bitmap, err = readWindowsBitmap(handle)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return clipboardImage{}, err
	}
	if paste && src.key != "" && src.path == "" {
		src.data, err = encodeWindowsClipboardImage(ctx, src.data, bitmap)
	}
	return src, err
}

func encodeWindowsClipboardImage(ctx context.Context, data []byte, bitmap *image.NRGBA) ([]byte, error) {
	var img image.Image
	if len(data) > 0 {
		cfg, err := png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, errors.New("invalid clipboard PNG")
		}
		if clipboardImageExceedsDecodeBudget(cfg.Width, cfg.Height) {
			return nil, errClipboardImageResourceLimit
		}
		src := bytes.NewReader(data)
		img, err = png.Decode(src)
		if err != nil {
			return nil, errors.New("invalid clipboard PNG")
		}
		// GlobalSize is the allocation size. Never attach padding after IEND.
		data = data[:len(data)-src.Len()]
	} else if bitmap != nil {
		img = bitmap
	} else {
		return nil, nil
	}
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	if max(width, height) > clipboardImageMaxLongEdge {
		w, h := scaledClipboardImageSize(width, height, clipboardImageMaxLongEdge)
		if bitmap != nil {
			img = downscaleNRGBA(bitmap, w, h)
		} else {
			img = downscaleImage(img, w, h)
		}
		data = nil
	}
	if len(data) == 0 {
		var buf bytes.Buffer
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := enc.Encode(&buf, img); err != nil {
			return nil, err
		}
		data = buf.Bytes()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// Ask GDI to convert palettes, masks and bottom-up bitmaps to top-down
// 32-bit BI_RGB. The unused fourth byte of CF_BITMAP is not an alpha channel.
func readWindowsBitmap(handle uintptr) (*image.NRGBA, error) {
	var bm struct {
		Type, Width, Height, WidthBytes int32
		Planes, BitsPixel               uint16
		Bits                            uintptr
	}
	n, _, err := clipboardGDI.NewProc("GetObjectW").Call(handle, unsafe.Sizeof(bm), uintptr(unsafe.Pointer(&bm)))
	if n != unsafe.Sizeof(bm) {
		return nil, windowsClipboardCallError("GetObjectW", err)
	}
	w, h := int(bm.Width), int(bm.Height)
	if w <= 0 || h <= 0 || clipboardImageExceedsDecodeBudget(w, h) {
		return nil, errClipboardImageResourceLimit
	}
	dc, _, err := clipboardGDI.NewProc("CreateCompatibleDC").Call(0)
	if dc == 0 {
		return nil, windowsClipboardCallError("CreateCompatibleDC", err)
	}
	defer func() { _, _, _ = clipboardGDI.NewProc("DeleteDC").Call(dc) }()
	// BITMAPINFOHEADER is 40 bytes, with planes and bit count packed as WORDs.
	info := [10]int32{40, bm.Width, -bm.Height, 1 | 32<<16}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	lines, _, err := clipboardGDI.NewProc("GetDIBits").Call(dc, handle, 0, uintptr(h), uintptr(unsafe.Pointer(&img.Pix[0])), uintptr(unsafe.Pointer(&info)), 0)
	if lines != uintptr(h) {
		return nil, windowsClipboardCallError("GetDIBits", err)
	}
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+2], img.Pix[i+3] = img.Pix[i+2], img.Pix[i], 255
	}
	return img, nil
}
