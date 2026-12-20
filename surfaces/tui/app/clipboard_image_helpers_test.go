//go:build !windows

package tuiapp

import (
	"bytes"
	"image"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestClipboardLinuxAndWSLHelpers(t *testing.T) {
	for _, reader := range []string{"xclip", "wl-paste", "powershell.exe"} {
		t.Run(reader, func(t *testing.T) {
			dir := t.TempDir()
			env := map[string]string{}
			if reader == "wl-paste" {
				env["WAYLAND_DISPLAY"] = "wayland-0"
			}
			if reader == "powershell.exe" {
				env["WSL_INTEROP"] = "/run/WSL/1_interop"
			}
			t.Cleanup(stubClipboardEnv(t, env))
			t.Setenv("PATH", dir)
			file := filepath.Join(dir, "a #1.png")
			t.Setenv("IMAGE", file)
			t.Setenv("URI", (&url.URL{Scheme: "file", Path: file}).String())
			write := func(name, script string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write(reader, `
case "$*" in
 "--list-types"|"-selection clipboard -t TARGETS -o")
    printf '%s\n' "$TYPE" ;;
 "--type text/uri-list --no-newline"|"-selection clipboard -t text/uri-list -o")
    printf '%s\r\n' "$URI" ;;
 "--type image/png --no-newline"|"-selection clipboard -t image/png -o")
    /bin/cat "$IMAGE" ;;
 *'$paste = $false'*|*'$paste = $true'*)
    if [ "$TYPE" = "image/png" ]; then
      printf '42\nimage\n'
      case "$*" in *'$paste = $true'*) /bin/cat "$IMAGE";; esac
    else
      printf '43\nfile\n%s' 'C:\pics\a #1.png'
    fi ;;
 *) exit 1 ;;
esac
`)
			write("wslpath", `
[ "$1" = "-u" ] && [ "$2" = 'C:\pics\a #1.png' ] || exit 1
printf '%s\n' "$IMAGE"
`)
			data := encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 2, 3)))
			for _, mime := range []string{"text/uri-list", "image/png"} {
				t.Setenv("TYPE", mime)
				probe, err := readClipboardImage(t.Context(), nil)
				if err != nil || probe.key == "" || len(probe.data) != 0 {
					t.Fatalf("probe %s: %+v %v", mime, probe, err)
				}
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
				var key string
				src, err := readClipboardImage(t.Context(), func(selection string) { key = selection })
				if mime == "image/png" && key != probe.key {
					t.Fatalf("missing early image recognition: %q", key)
				}
				if err != nil || src.key != probe.key {
					t.Fatalf("paste %s: %+v %v", mime, src, err)
				}
				_, temp, err := src.attach(t.Context())
				if err != nil || temp == file {
					t.Fatalf("attach %s: %v", mime, err)
				}
				cleanupPath(t, temp)
				if got, err := os.ReadFile(temp); err != nil || !bytes.Equal(got, data) {
					t.Fatalf("payload %s: %v", mime, err)
				}
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
