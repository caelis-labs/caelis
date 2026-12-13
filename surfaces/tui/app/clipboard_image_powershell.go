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
[Console]::Error.WriteLine('load System.Drawing')
Add-Type -AssemblyName System.Drawing
for ($attempt = 0; ; $attempt++) {
  try {
    [Console]::Error.WriteLine('open clipboard')
    $data = [System.Windows.Forms.Clipboard]::GetDataObject()
    [Console]::Error.WriteLine('check format')
    $format = [System.Windows.Forms.DataFormats]::Bitmap
    if ($null -eq $data -or !$data.GetDataPresent($format, $true)) {
      [Console]::Error.WriteLine('collect result')
      exit 0
    }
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

func windowsClipboardImageCommand() clipboardCommand {
	script := fmt.Sprintf(windowsClipboardScript, clipboardImageMaxPixels)
	return clipboardCommand{
		name:    "powershell.exe",
		args:    []string{"-NoProfile", "-NonInteractive", "-STA", "-ExecutionPolicy", "Bypass", "-Command", script},
		label:   "Windows clipboard image reader",
		timeout: clipboardImageCommandTimeout,
		stage:   windowsClipboardStage,
	}
}

func pasteWindowsClipboardImage(ctx context.Context) ([]string, string, error) {
	out, err := runClipboardOutputCommand(ctx, windowsClipboardImageCommand())
	if err != nil {
		return nil, "", err
	}
	return writeClipboardImageBytes(out, "image/png")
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
