package plugin

import (
	"errors"
	"io"
	"io/fs"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Desktop World contains hundreds of small support files. Hold the writes
// without a wall clock, then fail one while the staging tree is still private.
func TestBuiltinArchiveDrainsConcurrentWrites(t *testing.T) {
	root := t.TempDir()
	archive := fixtureRelease(t).archive
	synctest.Test(t, func(t *testing.T) {
		var started atomic.Int32
		failFirst := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		failed := errors.New("fixture write failed")
		go func() {
			done <- archive.extract(t.Context(), root, func(io.Reader, fs.FileMode, string) error {
				if started.Add(1) == 1 {
					<-failFirst
					return failed
				}
				<-release
				return nil
			})
		}()
		synctest.Wait()
		if n := started.Load(); n < 2 {
			t.Errorf("only %d write started before releasing the first file", n)
		}
		close(failFirst)
		synctest.Wait()
		select {
		case <-done:
			close(release)
			t.Fatal("returned with a staging write in flight")
		default:
		}
		close(release)
		if err := <-done; !errors.Is(err, failed) {
			t.Fatal("lost staging error", err)
		}
	})
}
