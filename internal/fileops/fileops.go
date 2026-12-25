// Package fileops provides the file moves and copies shared by the organizer
// and ingesters. When a destination name is taken, a variant with a timestamp
// suffix is used instead. Placements made by this process are serialized, so
// they never replace each other; only a file another process creates at the
// chosen name in the instant before the rename could be replaced.
package fileops

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// maxAttempts bounds the search for a free destination name.
const maxAttempts = 1000

var (
	// placeMu serializes choosing a free name and renaming into it.
	placeMu sync.Mutex
	tempSeq atomic.Uint64
)

// Move moves src to dst, or to a free variant of dst if that name is taken,
// and returns the final path. If src cannot be renamed (for example across
// filesystems), it is copied and then removed. A file that replaced src, or a
// change made to src, while it was being copied stays at src.
func Move(src, dst string) (string, error) {
	path, err := renameUnique(src, dst, nil)
	if err == nil || errors.Is(err, errNoFreeName) {
		return path, err
	}

	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	return moveCopy(in, dst)
}

// MoveOpen is Move for a file that is already open, as returned by Open. It
// moves nothing and returns ErrMoved when its path is gone or names another file:
// an overlapping move, the user or a newer version has taken it.
func MoveOpen(in *os.File, dst string) (string, error) {
	info, err := in.Stat()
	if err != nil {
		return "", err
	}
	path, err := renameUnique(in.Name(), dst, info)
	if err == nil || errors.Is(err, errNoFreeName) || errors.Is(err, ErrMoved) {
		return path, err
	}
	return moveCopy(in, dst)
}

// moveCopy moves in by copying it.
func moveCopy(in *os.File, dst string) (string, error) {
	path, copied, err := copyUnique(in, dst)
	if err != nil {
		return "", err
	}
	return path, removeCopied(in.Name(), copied)
}

// Copy copies in to dst, or to a free variant of dst if that name is taken,
// preserving permissions and keeping the modification time where the filesystem
// allows, and returning the final path. The data is written to a hidden
// temporary file in dst's directory and renamed into
// place, so anything watching that directory never sees a partial file.
func Copy(in *os.File, dst string) (string, error) {
	path, _, err := copyUnique(in, dst)
	return path, err
}

// copyUnique implements Copy and also describes in as it was before the copy.
func copyUnique(in *os.File, dst string) (string, fs.FileInfo, error) {
	tmpPath, info, err := copyToTemp(in, filepath.Dir(dst))
	if err != nil {
		return "", nil, err
	}

	path, err := renameUnique(tmpPath, dst, nil)
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, err
	}
	return path, info, nil
}

// removeCopied removes src if it is still the unchanged file described by
// copied. Checking src and then removing it by name could delete a file that
// replaced it in between, so src is first renamed to a private hidden name.
// Anything other than the copied file is put back, which also makes a watcher
// of the directory see it as new. A missing src is an error: an overlapping
// move of the same file has already taken it.
func removeCopied(src string, copied fs.FileInfo) error {
	claimed, err := claim(src)
	if err != nil {
		return err
	}

	info, err := os.Lstat(claimed)
	if err == nil && os.SameFile(info, copied) && info.Size() == copied.Size() && info.ModTime().Equal(copied.ModTime()) {
		return os.Remove(claimed)
	}
	if _, restoreErr := renameUnique(claimed, src, nil); restoreErr != nil {
		return fmt.Errorf("%s changed while it was copied and is kept as %s: %w", src, claimed, restoreErr)
	}
	return err
}

// claim renames path to an unused hidden name in the same directory and
// returns that name.
func claim(path string) (string, error) {
	for range maxAttempts {
		claimed := filepath.Join(filepath.Dir(path), hiddenName())
		if _, err := os.Lstat(claimed); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return claimed, os.Rename(path, claimed)
	}
	return "", fmt.Errorf("claiming %s: too many collisions", path)
}

// copyToTemp copies in into a new hidden temporary file in dir and returns its
// path and a description of in as it was before the copy. It reads all of in
// without moving its read position.
func copyToTemp(in *os.File, dir string) (string, fs.FileInfo, error) {
	info, err := in.Stat()
	if err != nil {
		return "", nil, err
	}

	tmp, err := createTemp(dir)
	if err != nil {
		return "", nil, err
	}
	tmpPath := tmp.Name()

	_, err = io.Copy(tmp, io.NewSectionReader(in, 0, math.MaxInt64))
	// Permission preservation is required; a mode error fails the copy.
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, err
	}
	// Timestamp preservation is best effort after the required mode update.
	_ = os.Chtimes(tmpPath, time.Now(), info.ModTime())
	return tmpPath, info, nil
}

// createTemp creates a new owner-only hidden file in dir.
func createTemp(dir string) (*os.File, error) {
	for range maxAttempts {
		f, err := os.OpenFile(filepath.Join(dir, hiddenName()), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, err
	}
	return nil, fmt.Errorf("creating temporary file in %s: too many collisions", dir)
}

// hiddenName returns a new hidden file name. The ".tmp" extension keeps
// Paperless-ngx from consuming the file.
func hiddenName() string {
	return fmt.Sprintf(".paperflow-%d-%d.tmp", os.Getpid(), tempSeq.Add(1))
}

var errNoFreeName = errors.New("no free destination name")

// ErrMoved reports that a path no longer names the file that was opened there.
var ErrMoved = errors.New("no longer the file that was opened")

// renameUnique renames src to the first name derived from dst that does not
// exist and returns that name. If want is given, src must still be that file; the
// check comes after waiting for other placements, which can take a while. A rename keeps Paperless-ngx's inotify
// consumer informed (IN_MOVED_TO), unlike a hard link.
func renameUnique(src, dst string, want fs.FileInfo) (string, error) {
	placeMu.Lock()
	defer placeMu.Unlock()

	if want != nil {
		info, err := os.Lstat(src)
		if err != nil || !os.SameFile(info, want) {
			return "", fmt.Errorf("%s: %w", src, ErrMoved)
		}
	}

	ts := time.Now().Unix()
	for n := range maxAttempts {
		path := candidate(dst, ts, n)
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return path, os.Rename(src, path)
		}
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("%w for %s after %d attempts", errNoFreeName, dst, maxAttempts)
}

// candidate returns the nth name to try for path: path itself, then
// name_<ts>.ext, then name_<ts>_<n>.ext.
func candidate(path string, ts int64, n int) string {
	if n == 0 {
		return path
	}
	ext := filepath.Ext(path)
	name := path[:len(path)-len(ext)] + "_" + strconv.FormatInt(ts, 10)
	if n > 1 {
		name += "_" + strconv.Itoa(n)
	}
	return name + ext
}
