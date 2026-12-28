package update

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Apply moves the files unpacked in stage into in.Dir. Each file it
// replaces goes to PreviousDirName first, so nothing is overwritten in
// place: renaming works for the running binary on every OS, including
// Windows, which refuses to overwrite a running .exe. If a move fails, the
// moves already made are undone. Files the new release no longer ships are
// left alone.
func (in *Install) Apply(stage string) error {
	prev := filepath.Join(in.Dir, PreviousDirName)
	if err := os.RemoveAll(prev); err != nil {
		return fmt.Errorf("remove the files of an earlier update: %w", err)
	}
	var files []string
	err := filepath.WalkDir(stage, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(stage, p)
		files = append(files, rel)
		return err
	})
	if err != nil {
		return err
	}

	type move struct{ from, to string }
	var done []move
	mv := func(from, to string) error {
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := rename(from, to); err != nil {
			return err
		}
		done = append(done, move{from, to})
		return nil
	}
	for _, rel := range files {
		dst := filepath.Join(in.Dir, rel)
		_, err := os.Lstat(dst)
		switch {
		case err == nil:
			err = mv(dst, filepath.Join(prev, rel))
		case errors.Is(err, fs.ErrNotExist):
			err = nil
		}
		if err == nil {
			err = mv(filepath.Join(stage, rel), dst)
		}
		if err != nil {
			var undoErr error
			for i := len(done) - 1; i >= 0; i-- {
				undoErr = errors.Join(undoErr, rename(done[i].to, done[i].from))
			}
			if undoErr != nil {
				return fmt.Errorf("replace %s: %w; some files could not be put back (%v): the previous ones are in %s", rel, err, undoErr, prev)
			}
			_ = os.RemoveAll(prev)
			_ = os.RemoveAll(filepath.Join(in.Dir, workDirName))
			return fmt.Errorf("replace %s: %w; nothing was changed", rel, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(in.Dir, workDirName))
	return nil
}

// rename retries briefly: on Windows an antivirus scan can hold a file
// that was just written.
func rename(from, to string) error {
	var err error
	for range 10 {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return err
}

// Cleanup removes what an update left in dir: the download and the files it
// replaced. The new version calls it once it is listening. On Windows the
// old binary stays locked until the old process has exited, so it retries
// for up to timeout.
func Cleanup(dir string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := errors.Join(os.RemoveAll(filepath.Join(dir, PreviousDirName)), os.RemoveAll(filepath.Join(dir, workDirName)))
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(500 * time.Millisecond)
	}
}
