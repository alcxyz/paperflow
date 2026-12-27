// Package fileops provides the file moves and copies shared by the organizer
// and ingesters. When a destination name is taken, a variant with a timestamp
// suffix is used instead. An existing file is never replaced, except on file
// systems without a rename that refuses to: there, a file that another process
// creates at the chosen name in the instant before the rename could be.
package fileops

import (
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

	removeFile = os.Remove       // replaced in tests
	atStep     = func(string) {} // called between the steps of a move, replaced in tests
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
// returns the content that is now at that path, open for reading from its start:
// in itself, or a copy that was made of it. The caller closes both.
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

	path, err := placeFile(src, dst, func() error { return checkIdentity(src, want) })
	if err != nil && !copyCanHelp(err) {
		return "", nil, err
	}
	if err != nil {
		return moveCopy(in, dst)
	}

	// Another file can take the name src in the instant between the check and the
	// rename. It then stays where it was sorted: moving it anywhere else could
	// move yet another file.
	sorted, err := openMoved(path, in, want)
	if err != nil {
		return "", nil, fmt.Errorf("%w: another file was sorted to %s: %v", ErrMoved, path, err)
	}
	return path, sorted, nil
}

// checkIdentity returns ErrMoved unless path names the file described by want.
func checkIdentity(path string, want fs.FileInfo) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, want) {
		return fmt.Errorf("%s: %w", path, ErrMoved)
	}
	return nil
}

// openMoved returns the content of the file at path, open for reading from its
// start. The error is ErrMoved unless that file is in, described by want, or has
// the same content. The content decides when the identity differs, because some
// file systems change a file's identity on a rename.
//
// Another program could then still change in, if that is another file, or the
// file at path. Neither may reach the ingestion, so a private copy is returned.
// If path is already empty, something moved the file on, and in is returned.
func openMoved(path string, in *os.File, want fs.FileInfo) (*os.File, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return in, nil
	}
	if err != nil {
		return nil, err
	}
	if os.SameFile(info, want) {
		return in, nil
	}
	if !info.Mode().IsRegular() || info.Size() != want.Size() {
		return nil, fmt.Errorf("%s: %w", in.Name(), ErrMoved)
	}

	private, sum, err := copyToTemp(in, filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	err = os.Remove(private.Name())
	if err == nil {
		err = checkSum(path, sum)
	}
	if err != nil {
		_ = private.Close()
		return nil, err
	}
	return private, nil
}

// copyCanHelp reports whether copying src can succeed where renaming it failed.
// A file that is in use, or that paperflow has no permission to rename, could be
// copied, but then not removed. Copying one that was moved could restore a file that was removed on
// purpose.
func copyCanHelp(err error) bool {
	return !errors.Is(err, errNoFreeName) && !errors.Is(err, ErrInUse) &&
		!errors.Is(err, fs.ErrPermission) && !errors.Is(err, ErrMoved)
}

// moveCopy implements MoveOpen by copying in. Once the copy has its final name,
// the move is done: the copy is never taken back, since something else may have
// changed it by then. The original is only touched after that, so a destination
// that does not accept the file causes no event for a watcher of the source.
//
// Where the system allows it, other programs cannot open the original for
// writing meanwhile. If one already has, the error is ErrInUse. Elsewhere, only
// checksums and file times show a change. A file on OverlayFS is not moved.
func moveCopy(in *os.File, dst string) (string, *os.File, error) {
	src := in.Name()
	block, err := blockWriters(in)
	if err != nil {
		return "", nil, err
	}
	defer block.release()
	before, err := in.Stat()
	if err != nil {
		return "", nil, err
	}
	copied, sum, err := copyToTemp(in, filepath.Dir(dst))
	if err != nil {
		return "", nil, err
	}
	atStep("copied")
	// The copy of a file that is being written can be a mix of versions. A second
	// read then gives another content, unless a program makes, undoes and repeats
	// the same changes in step with both reads.
	path := ""
	again, err := sumOf(in)
	if err == nil && again != sum {
		err = fmt.Errorf("%s: %w", src, ErrChanged)
	}
	if err == nil {
		err = checkUnchanged(src, before)
	}
	if err == nil {
		err = block.check()
	}
	if err == nil {
		path, err = renameUnique(copied.Name(), dst)
	}
	if err != nil {
		_ = copied.Close()
		_ = os.Remove(copied.Name())
		return "", nil, err
	}

	atStep("placed")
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

	atStep("claimed")

	original, err := openOriginal(claimed, sum)
	if err != nil {
		if _, restoreErr := renameUnique(claimed, path); restoreErr != nil {
			return fmt.Errorf("the original is kept as %s: %v, %v", claimed, err, restoreErr)
		}
		return fmt.Errorf("the original stays and will be moved too: %v", err)
	}
	// Open until the file is gone, to keep writers out.
	defer func() { _ = original.Close() }()
	if err := removeFile(claimed); err != nil {
		return fmt.Errorf("the original is kept as %s: %v", claimed, err)
	}
	return nil
}

// openOriginal opens the file at path and keeps other programs from writing to it
// until it is closed, where the system allows that. It returns ErrChanged or
// ErrInUse unless the content of the file has the checksum sum and no program is
// about to change it.
func openOriginal(path string, sum [sha256.Size]byte) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrChanged
	}
	file, err := Open(path)
	if err != nil {
		return nil, err
	}
	block, err := blockWriters(file)
	if err == nil {
		err = checkSum(path, sum)
	}
	if err == nil {
		atStep("compared")
		err = block.check()
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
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
	if sum, err = sumOf(file); err != nil {
		return sum, err
	}
	return sum, checkUnchanged(path, before)
}

// sumOf returns the checksum of the content of file. It does not move the read
// position of file.
func sumOf(file *os.File) (sum [sha256.Size]byte, err error) {
	hash := sha256.New()
	_, err = io.Copy(hash, io.NewSectionReader(file, 0, math.MaxInt64))
	hash.Sum(sum[:0])
	return sum, err
}

// claim renames path to an unused hidden name in the same directory and
// returns that name.
func claim(path string) (string, error) {
	for range maxAttempts {
		claimed := filepath.Join(filepath.Dir(path), hiddenName())
		if err := renameNew(path, claimed); errors.Is(err, fs.ErrExist) {
			continue
		} else if inUse(err) {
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

	// Opened before the mode is set, which may not allow reading.
	copied, err := openShared(tmpPath)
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
// from being moved: on Windows in most cases, on Linux if it can write to a file
// that has to be copied to another file system. Nothing was changed.
var ErrInUse = errors.New("in use by another program")

// ErrMoved reports that a path no longer names the file that was opened there.
var ErrMoved = errors.New("no longer the file that was opened")

// ErrChanged reports that a file changed or was replaced while it was copied.
// It was not moved. The change may not cause an event for a watcher, for example
// if only a time was set.
var ErrChanged = errors.New("changed while it was copied")

// renameUnique renames src to the first name derived from dst that does not
// exist and returns that name. A rename keeps Paperless-ngx's inotify
// consumer informed (IN_MOVED_TO), unlike a hard link.
func renameUnique(src, dst string) (string, error) {
	return placeFile(src, dst, func() error { return nil })
}

// placeFile implements renameUnique. It calls check right before the rename, and
// does not rename src if that returns an error.
func placeFile(src, dst string, check func() error) (string, error) {
	placeMu.Lock()
	defer placeMu.Unlock()

	ts := time.Now().Unix()
	for n := range maxAttempts {
		path := candidate(dst, ts, n)
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if err := check(); err != nil {
			return "", err
		}
		atStep("placing")
		err := renameNew(src, path)
		if errors.Is(err, fs.ErrExist) {
			continue // created meanwhile
		}
		if inUse(err) {
			return "", fmt.Errorf("%w: %w", ErrInUse, err)
		}
		return path, err
	}
	return "", fmt.Errorf("%w for %s after %d attempts", errNoFreeName, dst, maxAttempts)
}

// renameChecked is renameNew where the system has no such rename. A file that is
// created at dst between the two calls is replaced.
func renameChecked(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(src, dst)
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
