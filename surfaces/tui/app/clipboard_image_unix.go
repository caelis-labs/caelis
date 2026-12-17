package tuiapp

import (
	"context"
	"slices"
	"strings"
)

// Prefer an explicit image representation. A file manager may also advertise
// text/plain, which belongs to the text fallback, never to the file reader.
func readLinuxClipboardImage(ctx context.Context, recognized func(string)) (clipboardImage, error) {
	reader := "xclip"
	targets := []string{"-selection", "clipboard", "-t", "TARGETS", "-o"}
	if clipboardGetenv("WAYLAND_DISPLAY") != "" && commandAvailable("wl-paste") {
		reader = "wl-paste"
		targets = []string{"--list-types"}
	}
	run := func(args []string, limit int, onData func()) ([]byte, error) {
		return runClipboardOutputCommand(ctx, clipboardCommand{onData: onData, name: reader, args: args, label: reader + " clipboard reader", timeout: clipboardImageCommandTimeout, limit: limit})
	}
	get := func(target string, limit int, onData func()) ([]byte, error) {
		if reader == "wl-paste" {
			return run([]string{"--type", target, "--no-newline"}, limit, onData)
		}
		return run([]string{"-selection", "clipboard", "-t", target, "-o"}, limit, onData)
	}
	raw, err := run(targets, 1<<16, nil)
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
			raw, err := get(formats[i], 1<<16, nil)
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
		var timestamp []byte
		if reader == "xclip" && slices.Contains(formats, "TIMESTAMP") {
			stamp, err := get("TIMESTAMP", 128, nil)
			if err == nil {
				timestamp = stamp
				src.key += string(stamp)
			}
		}
		if recognized != nil {
			// Without a revision, announce only once the single data
			// transfer has begun. Never re-open the selection for binding.
			announce := func() { recognized(src.key) }
			if len(timestamp) > 0 {
				announce()
				announce = nil
			}
			src.data, err = get(mime, clipboardMaxTransfer, announce)
			if err == nil && len(timestamp) > 0 {
				current, e := get("TIMESTAMP", 128, nil)
				if e != nil || !slices.Equal(timestamp, current) {
					return clipboardImage{}, errClipboardImageRead
				}
			}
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
