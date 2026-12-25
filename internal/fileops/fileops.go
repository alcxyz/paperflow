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
	"log"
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

	removeFile = os.Remove // replaced in tests
)

// Move moves src to dst, or to a free variant of dst if that name is taken,
// and returns the final path. If src cannot be renamed (for example across
// filesystems), it is copied and then removed. If src is replaced or changes
// while it is copied, nothing is moved and the error is errChanged.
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
	path, moved, err := moveCopy(in, dst)
	if err != nil {
		return "", err
	}
	_ = moved.Close()
	return path, nil
}

// MoveOpen is Move for a file that is already open, as returned by Open. It also
// returns the moved file, open for reading from its start: in itself, or the
// copy that was made of it. The caller closes both.
//
// The error is ErrMoved when the path of in is gone or names another file: an
// overlapping move, the user or a newer version has taken it. That other file
// stays there.
func MoveOpen(in *os.File, dst string) (string, *os.File, error) {
	src := in.Name()
	want, err := in.Stat()
	if err != nil {
		return "", nil, err
	}

	path, err := renameUnique(src, dst)
	if err != nil && !copyCanHelp(err) {
		return "", nil, err
	}
	if err != nil {
		// Copying in could restore a file that was removed on purpose.
		if err := checkFile(src, in, want); err != nil {
			return "", nil, err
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
			return "", nil, fmt.Errorf("%w, and the other file is kept as %s: %v", err, path, restoreErr)
		}
		return "", nil, err
	}
	return path, in, nil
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

// moveCopy implements MoveOpen by copying in. It takes the copy back only while
// the original is in its place. The original is only touched once the copy has
// its final name, so a destination that does not accept the file causes no event
// for a watcher of the source.
func moveCopy(in *os.File, dst string) (string, *os.File, error) {
	path, copied, err := copyUnique(in, dst)
	if err != nil {
		return "", nil, err
	}
	err = removeSame(in.Name(), copied)
	if errors.Is(err, errKept) {
		// The original is not back in its place, so the copy has to stay.
		log.Printf("warning: %s was moved to %s, but %v", in.Name(), path, err)
		return path, copied, nil
	}
	if err != nil {
		if undoErr := removeSame(path, copied); undoErr != nil {
			// Not wrapped: ErrInUse would say that nothing was changed.
			err = fmt.Errorf("%v, and the copy was not removed: %v", err, undoErr)
		}
		_ = copied.Close()
		return "", nil, err
	}
	return path, copied, nil
}

// Copy copies in to dst, or to a free variant of dst if that name is taken,
// preserving permissions and keeping the modification time where the filesystem
// allows, and returning the final path. The data is written to a hidden
// temporary file in dst's directory and renamed into
// place, so anything watching that directory never sees a partial file.
func Copy(in *os.File, dst string) (string, error) {
	path, copied, err := copyUnique(in, dst)
	if err != nil {
		return "", err
	}
	_ = copied.Close()
	return path, nil
}

// copyUnique implements Copy and also returns the copy, open for reading.
func copyUnique(in *os.File, dst string) (string, *os.File, error) {
	copied, err := copyToTemp(in, filepath.Dir(dst))
	if err != nil {
		return "", nil, err
	}
	path, err := renameUnique(copied.Name(), dst)
	if err != nil {
		_ = copied.Close()
		_ = os.Remove(copied.Name())
		return "", nil, err
	}
	return path, copied, nil
}

// removeSame removes the file at path if it has the same content as want. A
// file that replaced it between checking and removing it by name would be lost,
// so it is first renamed to a private hidden name. Any other file is put back,
// which also makes a watcher of the directory see it as new, and gives
// errChanged. A missing file is an error too: something else has taken it.
//
// After errKept the file is still under its hidden name: it was the same but
// could not be removed, or it could not be put back. After any other error,
// path was left as it was.
func removeSame(path string, want *os.File) error {
	claimed, err := claim(path)
	if err != nil {
		return err
	}

	info, err := os.Lstat(claimed)
	if err == nil {
		same := false
		if info.Mode().IsRegular() {
			same, err = sameContent(claimed, want)
		}
		if err == nil && !same {
			err = errChanged
		}
	}
	if err == nil {
		if err := removeFile(claimed); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w as %s: %v", errKept, claimed, err)
		}
		return nil
	}
	if _, restoreErr := renameUnique(claimed, path); restoreErr != nil {
		// Not wrapped: ErrInUse would say that nothing was changed.
		return fmt.Errorf("%w as %s: %v, %v", errKept, claimed, err, restoreErr)
	}
	return fmt.Errorf("%s: %w", path, err)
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
		if err := os.Rename(path, claimed); inUse(err) {
			return "", fmt.Errorf("%w: %w", ErrInUse, err)
		} else if err != nil {
			return "", err
		}
		return claimed, nil
	}
	return "", fmt.Errorf("claiming %s: too many collisions", path)
}

// copyToTemp copies in into a new hidden temporary file in dir and returns that
// file, open for reading from its start. It reads all of in without moving its
// read position.
func copyToTemp(in *os.File, dir string) (*os.File, error) {
	info, err := in.Stat()
	if err != nil {
		return nil, err
	}

	tmp, err := createTemp(dir)
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()

	// Opened before the mode is set, which may not allow reading, and with Open,
	// so that the file can be renamed meanwhile.
	copied, err := Open(tmpPath)
	if err == nil {
		_, err = io.Copy(tmp, io.NewSectionReader(in, 0, math.MaxInt64))
	}
	// Permission preservation is required; a mode error fails the copy.
	if err == nil {
		err = tmp.Chmod(info.Mode().Perm())
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		if copied != nil {
			_ = copied.Close()
		}
		_ = os.Remove(tmpPath)
		return nil, err
	}
	// Timestamp preservation is best effort after the required mode update.
	_ = os.Chtimes(tmpPath, time.Now(), info.ModTime())
	return copied, nil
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

// errChanged reports that a file changed or was replaced while it was copied.
var errChanged = errors.New("changed while it was copied")

// errKept reports that a file could be neither removed nor put back.
var errKept = errors.New("a hidden file is kept")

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
