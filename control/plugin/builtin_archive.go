package plugin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type builtinArchive struct {
	name string
	data []byte
}

// walk visits validated entries under the archive's single package root. The
// reader is available only during the callback and is nil for directories.
func (a builtinArchive) walk(visit func(string, fs.FileMode, io.Reader) error) error {
	root := strings.TrimSuffix(strings.TrimSuffix(a.name, ".tar.gz"), ".zip")
	entry := func(name string, mode fs.FileMode, size uint64, src io.Reader) error {
		if size > 128<<20 || (mode.Type() != fs.ModeDir && !mode.IsRegular()) {
			return fmt.Errorf("invalid builtin archive entry %q", name)
		}
		if mode.IsDir() && strings.TrimSuffix(name, "/") == root {
			return nil
		}
		rel, ok := strings.CutPrefix(name, root+"/")
		if !ok || strings.Contains(rel, `\`) {
			return fmt.Errorf("invalid builtin archive entry %q", name)
		}
		local, err := filepath.Localize(strings.TrimSuffix(rel, "/"))
		if err != nil || local == "." {
			return fmt.Errorf("invalid builtin archive entry %q", name)
		}
		return visit(local, mode, src)
	}
	switch {
	case strings.HasSuffix(a.name, ".zip"):
		reader, err := zip.NewReader(bytes.NewReader(a.data), int64(len(a.data)))
		if err != nil {
			return err
		}
		for _, file := range reader.File {
			if file.FileInfo().IsDir() {
				err = entry(file.Name, file.Mode(), file.UncompressedSize64, nil)
			} else {
				src, openErr := file.Open()
				if openErr != nil {
					return openErr
				}
				err = entry(file.Name, file.Mode(), file.UncompressedSize64, src)
				_ = src.Close()
			}
			if err != nil {
				return err
			}
		}
	case strings.HasSuffix(a.name, ".tar.gz"):
		compressed, err := gzip.NewReader(bytes.NewReader(a.data))
		if err != nil {
			return err
		}
		defer compressed.Close()
		reader := tar.NewReader(compressed)
		for {
			file, err := reader.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			mode := file.FileInfo().Mode()
			switch file.Typeflag {
			case tar.TypeDir:
				err = entry(file.Name, mode, uint64(file.Size), nil)
			case tar.TypeReg:
				err = entry(file.Name, mode, uint64(file.Size), reader)
			default:
				return fmt.Errorf("invalid builtin archive entry %q", file.Name)
			}
			if err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unsupported builtin archive format: %s", a.name)
	}
	return nil
}

// Cold startup installs hundreds of small files into one private staging
// tree. Keep archive reads serial, overlap independent writes and join them
// before verification, publication or cleanup. Stream large entries directly.
func (a builtinArchive) extract(ctx context.Context, tmp string, write func(io.Reader, fs.FileMode, string) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var writers sync.WaitGroup
	slots := make(chan struct{}, 4)
	err := a.walk(func(rel string, mode fs.FileMode, src io.Reader) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		dest := filepath.Join(tmp, rel)
		if mode.IsDir() {
			return os.MkdirAll(dest, 0o700)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		const small = 64 << 10
		data, err := io.ReadAll(io.LimitReader(src, small+1))
		if err != nil {
			return err
		}
		if len(data) > small {
			return write(io.MultiReader(bytes.NewReader(data), src), mode, dest)
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		writers.Go(func() {
			defer func() { <-slots }()
			if err := write(bytes.NewReader(data), mode, dest); err != nil {
				cancel(err)
			}
		})
		return nil
	})
	if err != nil {
		cancel(err)
	}
	writers.Wait()
	return context.Cause(ctx)
}
