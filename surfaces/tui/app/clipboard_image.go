package tuiapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/caelis-labs/caelis/control/appserver"
)

const clipboardImageCommandTimeout = 8 * time.Second

const clipboardHintDuration = 4 * time.Second

type clipboardImageAvailableMsg struct {
	ctx context.Context
	key string
	err error
}

func (m *Model) probeClipboardImage() tea.Cmd {
	probe, system := m.cfg.HasClipboardImage, m.cfg.systemClipboardImages
	if (probe == nil && system == nil) || !m.focused || m.cancelClipboardProbe != nil || m.paste != nil || time.Now().Before(m.nextClipboardProbe) {
		return nil
	}
	ctx, cancel := context.WithCancel(contextOrBackground(m.cfg.Context))
	m.cancelClipboardProbe = cancel
	m.nextClipboardProbe = time.Now().Add(5 * time.Second)
	return func() tea.Msg {
		msg := clipboardImageAvailableMsg{ctx: ctx}
		if ctx.Err() == nil {
			if probe == nil {
				src, err := system(ctx, false)
				msg.key, msg.err = src.key, err
			} else if probe() {
				msg.key = "image"
			}
		}
		return msg
	}
}

func (m *Model) observeClipboardImage(msg clipboardImageAvailableMsg) {
	if msg.ctx.Err() != nil {
		return
	}
	m.cancelClipboardProbe()
	m.cancelClipboardProbe = nil
	if msg.err == nil && msg.key != m.clipboardImageKey {
		m.clipboardImageKey = msg.key
		m.clipboardHintUntil = time.Now().Add(clipboardHintDuration)
	}
}

func (m *Model) clipboardImageHint() string {
	if m.clipboardImageKey == "" || !time.Now().Before(m.clipboardHintUntil) || !m.focused || (m.cfg.systemClipboardImages == nil && m.cfg.PasteClipboardImage == nil) {
		return ""
	}
	return m.theme.HelpHintTextStyle().Render(m.keys.ImagePaste.Help().Key + " paste image")
}

func writeClipboardImageBytes(data []byte) ([]string, string, error) {
	if len(data) > clipboardMaxTransfer {
		return nil, "", errClipboardImageResourceLimit
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", errClipboardImageRead
	}
	if clipboardImageExceedsDecodeBudget(cfg.Width, cfg.Height) {
		return nil, "", errClipboardImageResourceLimit
	}
	file, err := createClipboardImageFile(clipboardImageExtension(format))
	if err != nil {
		return nil, "", err
	}
	path := file.Name()
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(path)
		if writeErr != nil {
			return nil, "", clipboardFileError("write temporary image", writeErr)
		}
		return nil, "", clipboardFileError("close temporary image", closeErr)
	}
	names, path, err := finalizeClipboardImageResult(path)
	if err != nil {
		return nil, "", err
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() > appserver.MaxPromptImageBytes {
		_ = os.Remove(path)
		return nil, "", errClipboardImageResourceLimit
	}
	return names, path, nil
}

// createClipboardImageFile reserves a unique file even when consecutive calls
// share a clock tick. The caller owns closing it and removing failed writes.
func createClipboardImageFile(ext string) (*os.File, error) {
	ext = strings.TrimSpace(ext)
	if ext == "" {
		ext = ".png"
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	dir := filepath.Join(os.TempDir(), clipboardImageTempDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, clipboardFileError("create temporary directory", err)
	}
	file, err := os.CreateTemp(dir, clipboardImageTempNamePref+"*"+ext)
	if err != nil {
		return nil, clipboardFileError("create temporary image", err)
	}
	return file, nil
}

func clipboardFileError(stage string, err error) error {
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		err = pathErr.Err
	}
	return fmt.Errorf("%s: %w", stage, err)
}

func commandAvailable(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}
