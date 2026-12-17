package tuiapp

import (
	"context"
	"slices"
	"strings"
)

// Prefer an explicit image representation. A file manager may also advertise
// text/plain, which belongs to the text fallback, never to the file reader.
func readLinuxClipboardImage(ctx context.Context, paste bool) (clipboardImage, error) {
	reader := "xclip"
	targets := []string{"-selection", "clipboard", "-t", "TARGETS", "-o"}
	if clipboardGetenv("WAYLAND_DISPLAY") != "" && commandAvailable("wl-paste") {
		reader = "wl-paste"
		targets = []string{"--list-types"}
	}
	run := func(args []string, limit int) ([]byte, error) {
		return runClipboardOutputCommand(ctx, clipboardCommand{name: reader, args: args, label: reader + " clipboard reader", timeout: clipboardImageCommandTimeout, limit: limit})
	}
	get := func(target string, limit int) ([]byte, error) {
		if reader == "wl-paste" {
			return run([]string{"--type", target, "--no-newline"}, limit)
		}
		return run([]string{"-selection", "clipboard", "-t", target, "-o"}, limit)
	}
	raw, err := run(targets, 1<<16)
	if err != nil {
		return clipboardImage{}, err
	}
	formats := strings.Fields(string(raw))
	for _, target := range []string{"image/png", "image/jpeg", "image/jpg", "image/webp", "image/gif", "image/tiff", "image/bmp", "image/x-bmp", "text/uri-list", "x-special/gnome-copied-files", "application/x-gnome-copied-files"} {
		i := slices.IndexFunc(formats, func(value string) bool { return strings.EqualFold(value, target) })
		if i < 0 {
			continue
		}
		if !strings.HasPrefix(target, "image/") {
			raw, err := get(formats[i], 1<<16)
			if err != nil {
				return clipboardImage{}, err
			}
			return linuxClipboardFile(string(raw)), nil
		}
		// Wayland offers have no sequence number in wl-paste. With no
		// timestamp, identical target sets are indistinguishable until
		// the selection clears or changes type.
		mime := formats[i]
		slices.Sort(formats)
		src := clipboardImage{key: strings.Join(formats, " ")}
		if reader == "xclip" && slices.Contains(formats, "TIMESTAMP") {
			stamp, err := get("TIMESTAMP", 128)
			if err == nil {
				src.key += string(stamp)
			}
		}
		if paste {
			src.data, err = get(mime, clipboardMaxTransfer)
		}
		return src, err
	}
	return clipboardImage{}, nil
}

func linuxClipboardFile(list string) clipboardImage {
	var uri string
	for line := range strings.Lines(list) {
		line = strings.TrimSpace(line)
		if line == "" || line == "copy" || line == "cut" || strings.HasPrefix(line, "#") {
			continue
		}
		if uri != "" {
			return clipboardImage{}
		}
		uri = line
	}
	return clipboardFileURL(uri, uri)
}
