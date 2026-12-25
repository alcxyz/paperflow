// Package fileops provides the file moves and copies shared by the organizer
// and ingesters. When a destination name is taken, a variant with a timestamp
// suffix is used instead. Placements made by this process are serialized, so
// they never replace each other; only a file another process creates at the
// chosen name in the instant before the rename could be replaced.
package fileops

import (
	"bytes"
	"crypto/sha256"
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
// filesystems), it is copied and then removed. If src changes while it is
// copied, nothing is moved and the error is ErrChanged.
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

	path, renamed, err := placeFile(src, dst, nil)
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
	// file that was moved shows which one it was. If path is already empty,
	// something moved the file on, and in still has its content.
	if err := checkFile(path, in, want); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", nil, putBack(path, src, renamed, err)
	}
	return path, in, nil
}

// putBack returns the file at path to src after it was moved by mistake, which
// also makes a watcher of the directory see it as new. A file that did not come
// from src, as described by renamed, was put at path by something else and
// stays there. It returns err with what happened to the file.
func putBack(path, src string, renamed fs.FileInfo, err error) error {
	if _, _, restoreErr := placeFile(path, src, renamed); errors.Is(restoreErr, errOtherFile) {
		return fmt.Errorf("%w, and %s is another file", err, path)
	} else if restoreErr != nil {
		// Not wrapped: ErrInUse would say that nothing was moved.
		return fmt.Errorf("%w, and the other file is kept as %s: %v", err, path, restoreErr)
	}
	return err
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

// moveCopy implements MoveOpen by copying in. Once the copy has its final name,
// the move is done: the copy is never taken back, since something else may have
// changed it by then. The original is only touched after that, so a destination
// that does not accept the file causes no event for a watcher of the source.
func moveCopy(in *os.File, dst string) (string, *os.File, error) {
	src := in.Name()
	before, err := in.Stat()
	if err != nil {
		return "", nil, err
	}
	copied, sum, err := copyToTemp(in, filepath.Dir(dst))
	if err != nil {
		return "", nil, err
	}
	// The copy of a file that is being written can be a mix of versions.
	path := ""
	if err = checkUnchanged(src, before); err == nil {
		path, err = renameUnique(copied.Name(), dst)
	}
	if err != nil {
		_ = copied.Close()
		_ = os.Remove(copied.Name())
		return "", nil, err
	}

	err = removeOriginal(src, sum)
	if errors.Is(err, fs.ErrNotExist) {
		// An overlapping move may have taken it, and hands it on.
		_ = copied.Close()
		return "", nil, fmt.Errorf("%w: it was copied to %s, but then gone from %s", ErrMoved, path, src)
	}
	if err != nil {
		log.Printf("warning: %s was copied to %s, but %v", src, path, err)
	}
	return path, copied, nil
}

// checkUnchanged returns ErrChanged if the file at path may have changed since
// before.
func checkUnchanged(path string, before fs.FileInfo) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != before.Size() ||
		!info.ModTime().Equal(before.ModTime()) || !changeTime(info).Equal(changeTime(before)) {
		return fmt.Errorf("%s: %w", path, ErrChanged)
	}
	return nil
}

// Copy copies in to dst, or to a free variant of dst if that name is taken,
// preserving permissions and keeping the modification time where the filesystem
// allows, and returning the final path. The data is written to a hidden
// temporary file in dst's directory and renamed into
// place, so anything watching that directory never sees a partial file.
func Copy(in *os.File, dst string) (string, error) {
	copied, _, err := copyToTemp(in, filepath.Dir(dst))
	if err != nil {
		return "", err
	}
	_ = copied.Close()

	path, err := renameUnique(copied.Name(), dst)
	if err != nil {
		_ = os.Remove(copied.Name())
		return "", err
	}
	return path, nil
}

// removeOriginal removes the file at path if its content has the checksum sum.
// The checksum is that of the original when it was copied: the copy itself may
// have been changed since by a program that works on sorted files.
//
// A file that replaced it between checking and removing it by name would be
// lost, so it is first renamed to a private hidden name. A file with another
// content is put back, which also makes a watcher of the directory see it as
// new. The error is fs.ErrNotExist only if there was no file at path.
func removeOriginal(path string, sum [sha256.Size]byte) error {
	claimed, err := claim(path)
	if err != nil {
		return fmt.Errorf("the original stays: %w", err)
	}

	if err := checkSum(claimed, sum); err != nil {
		if _, restoreErr := renameUnique(claimed, path); restoreErr != nil {
			return fmt.Errorf("the original is kept as %s: %v, %v", claimed, err, restoreErr)
		}
		return fmt.Errorf("the original stays and will be moved too: %v", err)
	}
	if err := removeFile(claimed); err != nil {
		return fmt.Errorf("the original is kept as %s: %v", claimed, err)
	}
	return nil
}

// checkSum returns ErrChanged unless the content of the file at path has the
// checksum sum and did not change while it was read.
func checkSum(path string, sum [sha256.Size]byte) error {
	var err error
	// Some network file systems report the times of a renamed file late, which
	// looks like a change.
	for range 3 {
		var got [sha256.Size]byte
		if got, err = readSum(path); err == nil && got != sum {
			return ErrChanged
		}
		if !errors.Is(err, ErrChanged) {
			return err
		}
	}
	return err
}

// readSum returns the checksum of the regular file at path. It returns
// ErrChanged if the file changed while it was read.
func readSum(path string) (sum [sha256.Size]byte, err error) {
	before, err := os.Lstat(path)
	if err != nil {
		return sum, err
	}
	if !before.Mode().IsRegular() {
		return sum, ErrChanged
	}
	file, err := Open(path)
	if err != nil {
		return sum, err
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return sum, err
	}
	hash.Sum(sum[:0])
	return sum, checkUnchanged(path, before)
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

// copyToTemp copies in into a new hidden temporary file in dir. It returns that
// file, open for reading from its start, and the checksum of what was read. It
// reads all of in without moving its read position.
func copyToTemp(in *os.File, dir string) (*os.File, [sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	info, err := in.Stat()
	if err != nil {
		return nil, sum, err
	}

	tmp, err := createTemp(dir)
	if err != nil {
		return nil, sum, err
	}
	tmpPath := tmp.Name()

	// Opened before the mode is set, which may not allow reading, and with Open,
	// so that the file can be renamed meanwhile.
	copied, err := Open(tmpPath)
	if err == nil {
		hash := sha256.New()
		_, err = io.Copy(io.MultiWriter(tmp, hash), io.NewSectionReader(in, 0, math.MaxInt64))
		hash.Sum(sum[:0])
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
		return nil, sum, err
	}
	// Timestamp preservation is best effort after the required mode update.
	_ = os.Chtimes(tmpPath, time.Now(), info.ModTime())
	return copied, sum, nil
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

// errOtherFile reports that a path names another file than expected.
var errOtherFile = errors.New("another file")

// ErrChanged reports that a file changed or was replaced while it was copied.
// It was not moved. The change may not cause an event for a watcher, for example
// if only a time was set.
var ErrChanged = errors.New("changed while it was copied")

// renameUnique renames src to the first name derived from dst that does not
// exist and returns that name. A rename keeps Paperless-ngx's inotify
// consumer informed (IN_MOVED_TO), unlike a hard link.
func renameUnique(src, dst string) (string, error) {
	path, _, err := placeFile(src, dst, nil)
	return path, err
}

// placeFile implements renameUnique and also describes the file at src as it was
// right before the rename. If want is not nil, any other file at src stays there
// and gives errOtherFile.
func placeFile(src, dst string, want fs.FileInfo) (string, fs.FileInfo, error) {
	placeMu.Lock()
	defer placeMu.Unlock()

	ts := time.Now().Unix()
	for n := range maxAttempts {
		path := candidate(dst, ts, n)
		_, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			info, err := os.Lstat(src)
			if err != nil {
				return "", nil, err
			}
			// Windows can leave reading the identity to the first comparison, by
			// which time another file can have the name src.
			_ = os.SameFile(info, info)
			if want != nil && !os.SameFile(info, want) {
				return "", nil, errOtherFile
			}
			err = os.Rename(src, path)
			if inUse(err) {
				return "", nil, fmt.Errorf("%w: %w", ErrInUse, err)
			}
			return path, info, err
		}
		if err != nil {
			return "", nil, err
		}
	}
	return "", nil, fmt.Errorf("%w for %s after %d attempts", errNoFreeName, dst, maxAttempts)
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
