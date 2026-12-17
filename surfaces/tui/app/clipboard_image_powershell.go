package tuiapp

import (
	"context"
	"fmt"
	"strings"
)

// Send binary PNG to the parent, including under WSL. Only Go creates files,
// so a killed process can never leave an unreported Windows temp path behind.
const windowsClipboardScript = `
$ErrorActionPreference = 'Stop'
[Console]::Error.WriteLine('load Windows Forms')
Add-Type -AssemblyName System.Windows.Forms
$paste = $%t
function Send-Header([string]$kind) {
  Add-Type -TypeDefinition 'public static class Clip { [System.Runtime.InteropServices.DllImport("user32.dll")] public static extern uint GetClipboardSequenceNumber(); }'
  $header = [Text.Encoding]::UTF8.GetBytes(([Clip]::GetClipboardSequenceNumber().ToString() + [char]10 + $kind + [char]10))
  [Console]::OpenStandardOutput().Write($header, 0, $header.Length)
}
[Console]::Error.WriteLine('load System.Drawing')
Add-Type -AssemblyName System.Drawing
for ($attempt = 0; ; $attempt++) {
  try {
    [Console]::Error.WriteLine('open clipboard')
    $data = [System.Windows.Forms.Clipboard]::GetDataObject()
    [Console]::Error.WriteLine('check format')
    $format = [System.Windows.Forms.DataFormats]::Bitmap
    if ($null -eq $data) { exit 0 }
    if ($data.GetDataPresent('PNG', $false)) {
      Send-Header 'image'
      if (!$paste) { exit 0 }
      $png = $data.GetData('PNG', $false)
      if ($png -is [IO.MemoryStream]) {
        $png.WriteTo([Console]::OpenStandardOutput())
        exit 0
      }
    }
    if (!$data.GetDataPresent($format, $true)) {
      if ($data.GetDataPresent('FileDrop', $false)) {
        $paths = $data.GetData('FileDrop', $false)
        if ($paths.Length -eq 1) {
          $bytes = [Text.Encoding]::UTF8.GetBytes($paths[0])
          Send-Header 'file'
          [Console]::OpenStandardOutput().Write($bytes, 0, $bytes.Length)
        }
      }
      exit 0
    }
    if (!$data.GetDataPresent('PNG', $false)) { Send-Header 'image' }
    if (!$paste) { exit 0 }
    [Console]::Error.WriteLine('get image')
    $image = $data.GetData($format, $true)
    if ($null -eq $image) { throw 'Image unavailable' }
    break
  } catch {
    # Retry only CLIPBRD_E_CANT_OPEN within the original process deadline.
    if ($attempt -ge 2 -or $_.Exception.GetBaseException().HResult -ne 0x800401D0) { throw }
    Start-Sleep -Milliseconds 50
  }
}
try {
  [Console]::Error.WriteLine('encode PNG')
  if ([long]$image.Width * $image.Height -gt %d) {
    [Console]::Error.WriteLine('image exceeds the decode resource limit')
    exit 1
  }
  $buffer = [System.IO.MemoryStream]::new()
  try {
    $image.Save($buffer, [System.Drawing.Imaging.ImageFormat]::Png)
    [Console]::Error.WriteLine('transfer PNG')
    $buffer.WriteTo([Console]::OpenStandardOutput())
  } finally {
    $buffer.Dispose()
  }
} finally {
  $image.Dispose()
}
[Console]::Error.WriteLine('collect result')
`

func windowsClipboardImageCommand(paste bool) clipboardCommand {
	script := fmt.Sprintf(windowsClipboardScript, paste, clipboardImageMaxPixels)
	return clipboardCommand{
		name:    "powershell.exe",
		args:    []string{"-NoProfile", "-NonInteractive", "-STA", "-ExecutionPolicy", "Bypass", "-Command", script},
		label:   "Windows clipboard image reader",
		timeout: clipboardImageCommandTimeout,
		stage:   windowsClipboardStage,
		limit:   clipboardMaxTransfer,
	}
}

func readWSLClipboardImage(ctx context.Context, recognized func(string)) (clipboardImage, error) {
	paste := recognized != nil
	cmd := windowsClipboardImageCommand(paste)
	cmd.onImage = recognized
	out, err := runClipboardOutputCommand(ctx, cmd)
	if err != nil {
		return clipboardImage{}, err
	}
	src, err := parseClipboardOutput(out)
	if err != nil || !paste || src.path == "" {
		return src, err
	}
	recognized(src.key)
	path, err := runClipboardOutputCommand(ctx, clipboardCommand{name: "wslpath", args: []string{"-u", src.path}, label: "WSL path conversion", limit: 1 << 16})
	src.path = strings.TrimRight(string(path), "\r\n")
	if src.path == "" || !strings.HasPrefix(src.path, "/") || strings.HasPrefix(src.path, "//") {
		return src, errClipboardImageRead
	}
	return src, err
}

// Only accept our markers. PowerShell error records can include arguments,
// script fragments, local paths, and other clipboard-derived information.
func windowsClipboardStage(stderr string) string {
	stage := "start PowerShell"
	for line := range strings.Lines(stderr) {
		switch marker := strings.TrimSpace(line); marker {
		case "load Windows Forms", "load System.Drawing", "open clipboard", "check format",
			"get image", "encode PNG", "transfer PNG", "collect result", "image exceeds the decode resource limit":
			stage = marker
		}
	}
	return stage
}
