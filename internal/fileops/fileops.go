// Package fileops provides the file moves and copies shared by the organizer
// and ingesters. When a destination name is taken, a variant with a timestamp
// suffix is used instead. Placements made by this process are serialized, so
// they never replace each other; only a file another process creates at the
// chosen name in the instant before the rename could be replaced.
package fileops

import (
	"bytes"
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
	path, err := renameUnique(src, dst)
	if err == nil || !copyCanHelp(err) {
		return path, err
	}

	in, err := Open(src)
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	return moveCopy(in, dst)
}

// MoveOpen is Move for a file that is already open, as returned by Open. It
// returns ErrMoved when its path is gone or names another file: an overlapping
// move, the user or a newer version has taken it. That other file stays there.
func MoveOpen(in *os.File, dst string) (string, error) {
	src := in.Name()
	want, err := in.Stat()
	if err != nil {
		return "", err
	}

	path, err := renameUnique(src, dst)
	if err != nil && !copyCanHelp(err) {
		return "", err
	}
	if err != nil {
		// Copying in could restore a file that was removed on purpose.
		if err := checkFile(src, in, want); err != nil {
			return "", err
		}
		return moveCopy(in, dst)
	}

	// Another file can take the name src until the rename itself, so only the
	// file that was moved shows which one it was. Putting another one back also
	// makes a watcher of the directory see it as new. If path is already empty,
	// something moved the file on, and in still has its content.
	if err := checkFile(path, in, want); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if _, restoreErr := renameUnique(path, src); restoreErr != nil {
			// Not wrapped: ErrInUse would say that nothing was moved.
			return "", fmt.Errorf("%w, and the other file is kept as %s: %v", err, path, restoreErr)
		}
		return "", err
	}
	return path, nil
}

// checkFile returns ErrMoved unless path names in, described by want, or a file
// with the same content. The content decides when the identity differs, because
// some file systems change a file's identity on a rename.
func checkFile(path string, in *os.File, want fs.FileInfo) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return err
	}
	if os.SameFile(info, want) {
		return nil
	}
	if info.Mode().IsRegular() && info.Size() == want.Size() {
		same, err := sameContent(path, in)
		if err != nil {
			return err
		}
		if same {
			return nil
		}
	}
	return fmt.Errorf("%s: %w", in.Name(), ErrMoved)
}

// sameContent reports whether the file at path has the same content as in. It
// does not move the read position of in.
func sameContent(path string, in *os.File) (bool, error) {
	other, err := Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = other.Close() }()

	want := io.NewSectionReader(in, 0, math.MaxInt64)
	wantBuf, gotBuf := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		wantN, wantErr := io.ReadFull(want, wantBuf)
		gotN, gotErr := io.ReadFull(other, gotBuf)
		wantEnd := wantErr == io.EOF || wantErr == io.ErrUnexpectedEOF
		gotEnd := gotErr == io.EOF || gotErr == io.ErrUnexpectedEOF
		if wantErr != nil && !wantEnd {
			return false, wantErr
		}
		if gotErr != nil && !gotEnd {
			return false, gotErr
		}
		if !bytes.Equal(wantBuf[:wantN], gotBuf[:gotN]) {
			return false, nil
		}
		if wantEnd || gotEnd {
			return wantEnd && gotEnd, nil
		}
	}
}

// copyCanHelp reports whether copying src can succeed where renaming it failed.
// A file in use could be copied, but then not removed.
func copyCanHelp(err error) bool {
	return !errors.Is(err, errNoFreeName) && !errors.Is(err, ErrInUse)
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

	path, err := renameUnique(tmpPath, dst)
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
	if _, restoreErr := renameUnique(claimed, src); restoreErr != nil {
		// Not wrapped: ErrInUse would say that nothing was moved.
		return fmt.Errorf("%s changed while it was copied and is kept as %s: %v", src, claimed, restoreErr)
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

// ErrInUse reports that another program has the file open in a way that keeps it
// from being moved. Nothing was changed. This happens only on Windows.
var ErrInUse = errors.New("in use by another program")

// ErrMoved reports that a path no longer names the file that was opened there.
var ErrMoved = errors.New("no longer the file that was opened")

// renameUnique renames src to the first name derived from dst that does not
// exist and returns that name. A rename keeps Paperless-ngx's inotify
// consumer informed (IN_MOVED_TO), unlike a hard link.
func renameUnique(src, dst string) (string, error) {
	placeMu.Lock()
	defer placeMu.Unlock()

	ts := time.Now().Unix()
	for n := range maxAttempts {
		path := candidate(dst, ts, n)
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			err := os.Rename(src, path)
			if inUse(err) {
				return "", fmt.Errorf("%w: %w", ErrInUse, err)
			}
			return path, err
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
