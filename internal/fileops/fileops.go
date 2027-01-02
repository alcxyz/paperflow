// Package fileops provides the file moves and copies shared by the organizer
// and ingesters. When a destination name is taken, a variant with a timestamp
// suffix is used instead. An existing file is never replaced. On file systems without a
// rename that refuses to, the name is first taken with an empty file: what another process
// puts there without regard for that file, in the instant before the rename, is replaced.
//
// A move opens both directories first and then works in those, so another directory
// that takes the place of one of them is not touched.
package fileops

import (
	"crypto/rand"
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
	"time"
)

// Sum is a checksum of the content of a file.
type Sum [sha256.Size]byte

// maxAttempts bounds the search for a free destination name.
const maxAttempts = 1000

var (
	// placeMu serializes choosing a free name and renaming into it.
	placeMu sync.Mutex

	rename     = renameNew       // replaced in tests
	removeFile = entry.remove    // replaced in tests
	sameVolume = onSameVolume    // replaced in tests
	syncFile   = (*os.File).Sync // replaced in tests
	atStep     = func(string) {} // called between the steps of a move, replaced in tests
)

// leaseWait bounds the last wait for a program that has a new copy open for writing.
const leaseWait = 64 * time.Millisecond

// MoveFile moves src, which was described by Describe, to dst, or to a free variant
// of dst if that name is taken, and returns the final path. If dst is on another file
// system, src is copied and then removed. If src changes while it is copied, nothing
// is moved and the error is ErrChanged.
//
// The error is ErrMoved if src names another file by now, or that of check, which is called
// at the start and again right before src or its copy gets a name at dst.
//
// If left is not nil, src was copied but is still there. copied is only called if src is
// copied, and can be nil.
func MoveFile(src string, want fs.FileInfo, dst string, check CheckDir, copied Copied) (path string, left *Left, err error) {
	defer reportInUse(&err)
	from, to, err := openEntries(src, dst, check)
	if err != nil {
		return "", nil, err
	}
	defer from.dir.close()
	defer to.dir.close()

	last := lastCheck{events: func() error { return check(from.dir.info) }}
	placed, err := placeFile(from, to, from.still(want).and(last))
	if err == nil {
		return placed.path(), nil, nil
	}
	if !crossDevice(err) {
		return "", nil, err
	}

	if !want.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%s is not a regular file: %w", src, ErrMoved)
	}
	atStep("opening")
	in, err := from.open()
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = in.Close() }()
	path, moved, left, err := moveCopy(in, want, nil, from, to, nil, last, copied)
	if err != nil {
		return "", nil, err
	}
	_ = moved.Close()
	return path, left, nil
}

// MoveOpen is MoveFile for a file that is already open, as returned by Open, and was
// described by Describe before that. It also
// returns the content that is now at that path, open for reading from its start:
// in itself, or another open file. The caller closes both.
//
// The error is ErrMoved when the path of in is gone or names another file: an
// overlapping move, the user or a newer version has taken it. That other file
// stays there. An error of check is returned too.
func MoveOpen(in *os.File, want fs.FileInfo, dst string, check CheckDir, copied Copied) (path string, sorted *os.File, left *Left, err error) {
	defer reportInUse(&err)
	// Another file can have taken the name before it was opened.
	if err := checkOpened(in, want); err != nil {
		return "", nil, nil, err
	}
	from, to, err := openEntries(in.Name(), dst, check)
	if err != nil {
		return "", nil, nil, err
	}
	defer from.dir.close()
	defer to.dir.close()

	last := lastCheck{events: func() error { return check(from.dir.info) }}
	placed, err := placeFile(from, to, from.still(want).and(last))
	if crossDevice(err) {
		return moveCopy(in, want, nil, from, to, nil, last, copied)
	}
	if err != nil {
		return "", nil, nil, err
	}
	// Another file can take the name in the instant between the check and the
	// rename. It then stays where it was sorted: moving it anywhere else could
	// move yet another file.
	sorted, err = openMoved(placed, in, want)
	if err != nil {
		return "", nil, nil, fmt.Errorf("%w: another file was sorted to %s: %w", ErrMoved, placed.path(), err)
	}
	return placed.path(), sorted, nil, nil
}

// openMoved returns the file at moved, open for reading from its start. The error is
// ErrMoved unless that file is in, described by want, or has the same content. The
// content decides when the identity differs, because some file systems change a
// file's identity on a rename.
//
// So what is ingested is what was sorted, with any changes made to it until then. If
// moved is already empty, something moved the file on, and in is returned.
func openMoved(moved entry, in *os.File, want fs.FileInfo) (*os.File, error) {
	info, err := moved.lstat()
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

	atStep("opening moved")
	sum, err := sumOf(in)
	if err != nil {
		return nil, err
	}
	file, err := openWith(moved, sum)
	if errors.Is(err, ErrChanged) || errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %v", ErrMoved, err)
	}
	return file, err
}

// openWith opens a file for reading, which other programs may have open for writing.
// The error is ErrChanged unless its content has the checksum sum. It is the open file
// that is compared, because the name can lead to another one at any time.
func openWith(e entry, sum Sum) (*os.File, error) {
	file, err := e.openShared()
	if err != nil {
		return nil, err
	}
	atStep("comparing")
	if err := checkOpen(file, sum); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// CheckDir returns an error unless dir is the directory that has the original of a
// move. Another one can have taken its place since the file was found.
type CheckDir func(dir fs.FileInfo) error

// lastCheck is what has to hold right before a rename, in three stages. Each can be nil. A look
// at one file is out of date once another one has taken long, so all that can take long comes
// first, for every file, and then one quick look at each of them.
type lastCheck struct {
	// long can take long, such as listing a directory or reading a file.
	long func() error
	// files looks at each file once. It returns errAgain if one has changed since long, and
	// long has to decide what that means.
	files func() error
	// events only looks at what is in memory. An event for a new file can arrive at any time
	// before that.
	events func() error
}

var (
	noLastCheck lastCheck
	errAgain    = errors.New("changed since it was read")
)

// maxLooks bounds how often a lastCheck starts again.
const maxLooks = 4

func (l lastCheck) run() error {
	for range maxLooks {
		err := all(l.long, l.files, l.events)()
		if !errors.Is(err, errAgain) {
			return err
		}
	}
	return fmt.Errorf("the file changes all the time: %w", ErrChanged)
}

// and joins two checks stage by stage.
func (l lastCheck) and(other lastCheck) lastCheck {
	return lastCheck{all(l.long, other.long), all(l.files, other.files), all(l.events, other.events)}
}

// all returns a function that calls those that are not nil, until one returns an error.
func all(checks ...func() error) func() error {
	return func() error {
		for _, check := range checks {
			if check != nil {
				if err := check(); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// Describe describes the file at path, including the identity that os.SameFile
// compares. On Windows, os.Lstat leaves reading the identity to the first
// comparison, by which time another file can have the same name.
func Describe(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	return withIdentity(path, info, err)
}

// StatDir is Describe for a directory. It follows symbolic links.
func StatDir(dir string) (fs.FileInfo, error) {
	info, err := os.Stat(dir)
	return withIdentity(dir, info, err)
}

// checkOpened returns an error unless the open file is the one that was described by
// Describe: ErrMoved for another one, which has an event of its own, and ErrChanged if it
// was changed since.
func checkOpened(file *os.File, described fs.FileInfo) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !sameIdentity(info, described) {
		return fmt.Errorf("%s: %w", file.Name(), ErrMoved)
	}
	if !unchanged(info, described) {
		return fmt.Errorf("%s: %w", file.Name(), ErrChanged)
	}
	return nil
}

// Unchanged reports whether two descriptions of a regular file have the same size and
// times. On Unix, a file that took the name of another one also has another change time,
// except on file systems without one. The identity is not compared, because some file
// systems change it over time.
func Unchanged(info, before fs.FileInfo) bool { return unchanged(info, before) }

func withIdentity(path string, info fs.FileInfo, err error) (fs.FileInfo, error) {
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, info) {
		return nil, fmt.Errorf("cannot identify %s", path)
	}
	return info, nil
}

// moveCopy implements MoveOpen by copying in. Once the copy has its final name,
// the move is done: the copy is never taken back, since something else may have
// changed it by then. The original is only touched after that, so a destination
// that does not accept the file causes no event for a watcher of the source.
//
// Where the system allows it, other programs cannot open the original for
// writing meanwhile. If one already has, the error is ErrInUse. Elsewhere, only
// checksums and file times show a change. A file on OverlayFS is not moved. The error
// is also ErrInUse if another program keeps the original from being removed.
//
// The error is ErrMoved if in is another file than want describes, and ErrChanged if it was
// changed since.
//
// It calls last right before the copy gets its final name, and ends with an error of that.
// If taken is not nil, it is the original, which was claimed already and is at src.
//
// An original that cannot be removed is no error: the copy is complete.
func moveCopy(in *os.File, want fs.FileInfo, ref *Ref, src, dst entry, taken *claimed, last lastCheck, onCopied Copied) (path string, sorted *os.File, left *Left, err error) {
	block, err := blockWriters(in)
	if err != nil {
		return "", nil, nil, err
	}
	defer block.release()
	before, err := in.Stat()
	if err != nil {
		return "", nil, nil, err
	}
	if err := checkOpened(in, want); err != nil {
		return "", nil, nil, err
	}
	if err := src.is(before); err != nil {
		return "", nil, nil, err
	}
	if !block.held() {
		// Needed later, see checkSum. If the disk refuses it, there must be no copy yet.
		if err := flush(in); err != nil {
			return "", nil, nil, err
		}
	}
	allow, err := src.keepRemovable(in)
	if err != nil {
		return "", nil, nil, err
	}
	defer allow()
	copied, err := copyToTemp(in, dst.dir, ref)
	if err != nil {
		return "", nil, nil, err
	}
	defer copied.release()
	// The copy of a file that is being written can be a mix of versions. A second
	// read then gives another content, unless a program makes, undoes and repeats
	// the same changes in step with both reads.
	again, err := sumOf(in)
	if err == nil && again != copied.sum {
		err = fmt.Errorf("%s: %w", src.path(), ErrChanged)
	}
	if err == nil {
		err = checkUnchanged(src, before)
	}
	if err == nil {
		err = block.check()
	}
	if err == nil {
		if taken == nil {
			// Something else can have moved the original meanwhile. Its copy must not get a
			// name then: it would stay as a second one.
			if ref == nil {
				last = src.still(before).and(last)
			} else {
				// Paperflow gave this file its name. Some file systems list that with
				// another form of its characters.
				last = lastCheck{files: func() error { return src.isUnchanged(before) }}.and(last)
			}
		}
		err = copied.place(dst, last)
	}
	if err != nil {
		copied.discard()
		return "", nil, nil, err
	}

	atStep("placed")
	path = copied.at.path()
	// The check comes last, because writing to a disk can take long.
	err = storeNames(dst.dir)
	if err == nil {
		err = copied.checkPlaced()
	}
	if err != nil {
		// What is there now must not be ingested either.
		_ = copied.file.Close()
		return "", nil, nil, fmt.Errorf("%w: %s was copied to %s, but the original stays: %v", ErrPlaced, src.path(), path, err)
	}
	if onCopied != nil {
		done := onCopied(copied.sum)
		defer func() { done(left) }()
	}
	if taken == nil {
		atStep("claiming")
		// Another file with the same content can have the name by now. It has an event of
		// its own, and can still be incomplete.
		if err = src.isUnchanged(before); err != nil {
			left = locate(src, before, copied.sum)
		} else if taken, err = claim(src); err != nil {
			left = taken.locate(before, copied.sum)
		} else {
			defer taken.close()
		}
		if err != nil {
			err = fmt.Errorf("the original stays: %w", err)
		}
	}
	if err == nil {
		left, err = taken.removeOriginal(before, copied.sum)
	}
	if left == nil && IsGone(err) {
		// An overlapping move may have taken it, and hands it on.
		_ = copied.file.Close()
		return "", nil, nil, fmt.Errorf("%w: it was copied to %s, but then gone from %s", ErrMoved, path, src.path())
	}
	if err != nil {
		log.Printf("warning: %s was copied to %s, but %v", src.path(), path, err)
		if left != nil && left.Path != "" && left.Path != src.path() {
			log.Printf("warning: the original of %s is %s now", path, left.Path)
		}
	}
	return path, copied.file, left, nil
}

// Left describes an original that is still there although its copy is complete, for example
// because another program disturbed the last check. It must not be moved again as long as
// it has the content of the copy: each attempt would add another copy, without end if the
// same happens each time.
type Left struct {
	// Path is where the original is: at its own name, at a free variant of that if another
	// file has it, or at a hidden one if it could not be put back. It is empty if that could
	// not be found out: a server can carry out a rename and report an error, or be gone.
	Path string
	Sum  Sum // of the copy
}

// Copied is called once the copy of a document with the checksum sum has its final name, and
// before its original is touched. From then on, the original can appear under another name at
// any moment. done is called once no more of that happens: with nil if the original is gone,
// or is known to be another document.
type Copied func(sum Sum) (done func(left *Left))

// SumOf returns the checksum of the content of the file at path.
func SumOf(path string) (Sum, error) {
	file, err := Open(path)
	if err != nil {
		return Sum{}, err
	}
	defer func() { _ = file.Close() }()
	return sumOf(file)
}

// locate returns nil only if the original, described by want, of the document with the checksum
// sum is known not to be at a name.
func locate(at entry, want fs.FileInfo, sum Sum) *Left {
	if there, err := isAt(at, want, sum); err != nil {
		return &Left{Sum: sum}
	} else if !there {
		return nil
	}
	return &Left{at.path(), sum}
}

// locate is for a file that may or may not have its hidden name: a rename can fail after a
// server has carried it out. What has the hidden name is returned whatever it is, because
// nobody sees it there.
func (c *claimed) locate(want fs.FileInfo, sum Sum) *Left {
	if _, err := c.at.lstat(); err == nil {
		return &Left{c.at.path(), sum}
	} else if !IsGone(err) {
		return &Left{Sum: sum}
	}
	return locate(c.from, want, sum)
}

// isAt reports whether the document is at a name. If nothing is there, or something else,
// that is no error. If a look fails, for example because a server is gone for a moment, it is.
func isAt(at entry, want fs.FileInfo, sum Sum) (bool, error) {
	info, err := at.lstat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() != want.Size()) {
		return false, nil
	}
	var got Sum
	if err == nil {
		var file *os.File
		if file, err = at.openShared(); err == nil {
			got, err = sumOf(file)
			_ = file.Close()
		}
	}
	if IsGone(err) {
		return false, nil
	}
	// The times do not count: a program can set them each time.
	return err == nil && got == sum, err
}

// IsGone reports whether err shows that there is no file. Unlike fs.ErrNotExist, this is not
// so for a server that cannot be reached, for which Windows has an error of its own.
func IsGone(err error) bool { return errors.Is(err, fs.ErrNotExist) && !isUnreachable(err) }

// checkUnchanged returns ErrChanged if the file may have changed since before.
func checkUnchanged(file entry, before fs.FileInfo) error {
	info, err := file.lstat()
	if IsGone(err) {
		return fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return err
	}
	if !unchanged(info, before) {
		return fmt.Errorf("%s: %w", file.path(), ErrChanged)
	}
	return nil
}

func unchanged(info, before fs.FileInfo) bool {
	return info.Mode().IsRegular() && info.Size() == before.Size() &&
		info.ModTime().Equal(before.ModTime()) && changeTime(info).Equal(changeTime(before))
}

// Copy copies in to dst, or to a free variant of dst if that name is taken,
// preserving permissions and keeping the modification time where the filesystem
// allows, and returning the final path. The data is written to a hidden
// temporary file in dst's directory and renamed into
// place, so anything watching that directory never sees a partial file, except for an empty
// one where placeFile has to take the name first.
//
// It also returns what MoveRef needs to find the copy again.
func Copy(in *os.File, dst string) (string, Ref, error) {
	dir, err := openFolder(filepath.Dir(dst))
	if err != nil {
		return "", Ref{}, err
	}
	defer dir.close()
	copied, err := copyToTemp(in, dir, nil)
	if err != nil {
		return "", Ref{}, err
	}
	defer copied.release()
	if err := copied.place(entry{dir, filepath.Base(dst)}, noLastCheck); err != nil {
		copied.discard()
		return "", Ref{}, err
	}
	defer func() { _ = copied.file.Close() }()

	atStep("placed")
	path := copied.at.path()
	// Nothing but Paperless-ngx is expected to work on files here, so unlike after a
	// move, any change is an error. It can already have taken the file.
	if err := checkSum(copied.at, copied.sum, false); err != nil && !IsGone(err) {
		return "", Ref{}, fmt.Errorf("%s is not the document: %w", path, err)
	}
	return path, Ref{copied.sum, copied.parts, dir.info}, nil
}

// Ref identifies a file that was made by Copy.
type Ref struct {
	sum   Sum
	parts []Sum // of each partSize bytes
	dir   fs.FileInfo
}

// MoveRef moves a file that was made by Copy to dst, or to a free variant of dst, and
// returns the final path. The error is ErrMoved if src is another file by now, or in
// another directory. The content decides: another file can get the name, and even the
// identity, of one that was taken.
//
// Only the content of the document is ever written to another file system. On the same
// one, a program that has the file open can still change it after the check, and that
// change goes with the file. Nothing is brought back from the directory of dst.
func MoveRef(src string, ref Ref, dst string) (path string, err error) {
	defer reportInUse(&err)
	from, to, err := openEntries(src, dst, func(dir fs.FileInfo) error {
		if !os.SameFile(dir, ref.dir) {
			return fmt.Errorf("%s is in another directory: %w", src, ErrMoved)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	defer from.dir.close()
	defer to.dir.close()

	info, err := from.lstat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file: %w", src, ErrMoved)
	}
	in, err := from.open()
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	// A rename works without it, so only a program that is writing matters here.
	block, err := blockWriters(in)
	if errors.Is(err, ErrInUse) {
		return "", err
	}
	defer block.release()

	// Checked before the file is touched: another one stays as it is, without any event.
	if err := checkOpen(in, ref.sum); errors.Is(err, ErrChanged) {
		return "", fmt.Errorf("%s has another content: %w", src, ErrMoved)
	} else if err != nil {
		return "", err
	}
	if sameVolume(from.dir, to.dir) {
		return moveClaimed(in, ref, from, to)
	}
	path, moved, _, err := moveCopy(in, info, &ref, from, to, nil, noLastCheck, nil)
	if err != nil {
		return "", err
	}
	_ = moved.Close()
	return path, nil
}

// moveClaimed moves src, which is open as in, by renaming it. Another file can take the
// name right before that and would be moved in its place, so src first gets a hidden name
// in its own directory. If it cannot be moved, or is neither in nor has the content of
// ref, it is put back.
func moveClaimed(in *os.File, ref Ref, src, dst entry) (string, error) {
	want, err := in.Stat()
	if err != nil {
		return "", err
	}
	// It could otherwise get stuck at the hidden name.
	allow, err := src.keepRemovable(in)
	if err != nil {
		return "", err
	}
	defer allow()
	atStep("claiming")
	taken, err := claim(src)
	if IsGone(err) {
		return "", fmt.Errorf("%w: %w", ErrMoved, err)
	}
	if err != nil {
		return "", err
	}
	defer taken.close()
	atStep("claimed")
	path, err := taken.move(want, ref, dst)
	if err != nil {
		if _, backErr := taken.putBack(); backErr != nil {
			return "", fmt.Errorf("%s is kept as %s: %w, %v", src.path(), taken.at.path(), err, backErr)
		}
		return "", err
	}
	return path, nil
}

// move implements moveClaimed for the claimed file.
func (c *claimed) move(want fs.FileInfo, ref Ref, dst entry) (string, error) {
	if c.file == nil {
		return "", fmt.Errorf("%s: %w", c.from.path(), ErrMoved)
	}
	if !sameIdentity(c.info, want) { // some file systems change the identity on a rename
		if err := checkOpen(c.file, ref.sum); errors.Is(err, ErrChanged) {
			return "", fmt.Errorf("%s: %w", c.from.path(), ErrMoved)
		} else if err != nil {
			return "", err
		}
	}
	placed, err := placeFile(c.at, dst, c.still())
	if err == nil {
		return placed.path(), nil
	}
	if !crossDevice(err) {
		return "", err
	}
	// For example two mounts of one file system. The file is copied from its hidden name:
	// Paperless-ngx would ingest it again if it got the earlier one back.
	path, moved, _, err := moveCopy(c.file, c.info, &ref, c.at, dst, c, noLastCheck, nil)
	if err != nil {
		return "", err
	}
	_ = moved.Close()
	return path, nil
}

// removeOriginal removes the claimed file if it still has the size and modification time of
// want and its content has the checksum sum. A new file can start with the same content. The
// checksum is that of the original when it was copied: the copy itself may have been
// changed since by a program that works on sorted files.
//
// Otherwise it is put back, which also makes a watcher of the directory see it as new. It is
// returned wherever it is, unless it is known to be another document.
func (c *claimed) removeOriginal(want fs.FileInfo, sum Sum) (*Left, error) {
	atStep("claimed")
	var original *os.File
	var err error
	// A rename changes the change time, and on some file systems the identity.
	if c.info.Size() != want.Size() || !c.info.ModTime().Equal(want.ModTime()) {
		err = ErrChanged
	} else {
		original, err = c.openOriginal(sum)
	}
	if err != nil {
		back, backErr := c.putBack()
		if backErr != nil {
			err = fmt.Errorf("the original stays: %v; putting it back from %s: %v", err, c.at.path(), backErr)
			left := c.locate(want, sum)
			if left == nil {
				left = &Left{Sum: sum} // the rename can have been carried out with another name
			}
			return left, err
		}
		left := locate(back, want, sum)
		if left == nil {
			return nil, fmt.Errorf("the original stays as a new file: %v", err)
		}
		return left, fmt.Errorf("the original stays: %v", err)
	}
	// Open until the file is gone, to keep writers out.
	defer func() { _ = original.Close() }()
	if err := c.at.removeOnly(original); err != nil {
		err = fmt.Errorf("the original could not be removed: %v", err)
		if _, lookErr := c.at.lstat(); IsGone(lookErr) {
			return nil, err
		}
		return &Left{c.at.path(), sum}, err
	}
	return nil, nil
}

// openOriginal opens the claimed file and keeps other programs from writing to it until it
// is closed, where the system allows that. It returns ErrChanged or ErrInUse unless the
// content of the file has the checksum sum and no program is about to change it.
func (c *claimed) openOriginal(sum Sum) (*os.File, error) {
	if c.file == nil {
		return nil, ErrChanged
	}
	file, err := c.at.open()
	if err != nil {
		return nil, err
	}
	block, err := blockWriters(file)
	if err == nil {
		err = sameFile(file, c.file) // not another one with the same content
	}
	if err == nil {
		// By name, for file systems where identities do not differ.
		err = checkSum(c.at, sum, !block.held())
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

// checkSum returns ErrChanged unless the content of a file has the checksum sum and
// did not change while it was read.
//
// A program that has the file mapped into memory can change a page again without
// changing the file times. If flushed is set, the pages are written out first, after which
// the next change of each one sets the times on most file systems, and once more after
// reading, for systems that only set them when a page is written out.
func checkSum(file entry, sum Sum, flushed bool) error {
	_, err := readSum(file, sum, flushed)
	return err
}

// readSum is checkSum, and also returns the description that the file had all the time while it
// was read.
func readSum(file entry, sum Sum, flushed bool) (before fs.FileInfo, err error) {
	err = compare(sum, func() (sum Sum, err error) {
		if flushed {
			if err = flushNamed(file); err != nil {
				return sum, err
			}
		}
		// Right before the file is opened, and not after anything that can take long: where
		// identities do not differ, nothing else ties the description to the content.
		before, err = file.lstat()
		if err != nil {
			return sum, err
		}
		if !before.Mode().IsRegular() {
			return sum, ErrChanged
		}
		in, err := file.open()
		if err != nil {
			return sum, err
		}
		defer func() { _ = in.Close() }()
		if sum, err = sumOf(in); err != nil {
			return sum, err
		}
		atStep("read")
		if flushed {
			if err = flush(in); err != nil {
				return sum, err
			}
		}
		return sum, checkUnchanged(file, before)
	})
	return before, err
}

// flushNamed is flush for the file that has a name.
func flushNamed(file entry) error {
	if info, err := file.lstat(); err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return ErrChanged
	}
	in, err := file.open()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	atStep("flushing")
	return flush(in)
}

// flush writes the changes to a file out, where the file system can do that.
func flush(file *os.File) error {
	err := syncFile(file)
	if errors.Is(err, errors.ErrUnsupported) || cannotFlush(err) {
		return nil
	}
	return err
}

// checkOpen is checkSum for an open file, whatever has its name by now.
func checkOpen(file *os.File, sum Sum) error {
	return compare(sum, func() (sum Sum, err error) {
		before, err := file.Stat()
		if err != nil {
			return sum, err
		}
		if sum, err = sumOf(file); err != nil {
			return sum, err
		}
		atStep("read")
		after, err := file.Stat()
		if err == nil && !unchanged(after, before) {
			err = fmt.Errorf("%s: %w", file.Name(), ErrChanged)
		}
		return sum, err
	})
}

// compare returns ErrChanged unless read returns the checksum sum. If read returns
// ErrChanged, the file changed while it was read.
func compare(sum Sum, read func() (Sum, error)) error {
	var err error
	// Some network file systems report the times of a renamed file late, which
	// looks like a change.
	for range 3 {
		var got Sum
		if got, err = read(); err == nil && got != sum {
			return ErrChanged
		}
		if !errors.Is(err, ErrChanged) {
			return err
		}
	}
	return err
}

// sumOf returns the checksum of the content of file. It does not move the read
// position of file.
func sumOf(file *os.File) (sum Sum, err error) {
	hash := sha256.New()
	_, err = io.Copy(hash, io.NewSectionReader(file, 0, math.MaxInt64))
	hash.Sum(sum[:0])
	return sum, err
}

// claimed is a file that has a hidden name, so that no other file can take its place by
// name between checking and moving or removing it.
type claimed struct {
	at, from entry
	info     fs.FileInfo
	seen     *os.File // from look, keeps another file from getting its identity
	file     *os.File // open for reading; can be nil, see hold
}

// claim renames src to a new hidden name in the same directory. If there was no file src,
// IsGone is true for the error. After an error, the result only has the hidden name, and the
// file can be there: a server can carry out a rename and report an error. So claim does not
// try another name.
func claim(src entry) (*claimed, error) {
	taken := &claimed{at: entry{src.dir, hiddenName()}, from: src}
	if err := rename(src, taken.at, noLastCheck); inUse(err) {
		return taken, fmt.Errorf("%w: %w", ErrInUse, err)
	} else if err != nil {
		return taken, err
	}
	if err := taken.hold(); err != nil {
		taken.close()
		return taken, fmt.Errorf("%s was renamed to %s: %v", src.path(), taken.at.path(), err)
	}
	atStep("held")
	return taken, nil
}

// hold describes the file, in one look at its hidden name, and opens it. Whatever the look
// finds is what putBack puts back. Any other file, which can have the name at any later
// time, must not get the name of a document, so no later look counts. If the file is not a
// regular one or cannot be read, it is not the document, and is only described.
func (c *claimed) hold() (err error) {
	if c.seen, c.info, err = c.at.look(); err != nil {
		return err
	}
	atStep("described claimed")
	if !c.info.Mode().IsRegular() {
		return nil
	}
	file, err := c.at.openShared()
	if err != nil {
		return nil
	}
	if info, err := file.Stat(); err != nil || !sameIdentity(info, c.info) {
		_ = file.Close()
		return nil
	}
	c.file = file
	atStep("opened claimed")
	return nil
}

func (c *claimed) close() {
	for _, file := range []*os.File{c.file, c.seen} {
		if file != nil {
			_ = file.Close()
		}
	}
}

// putBack gives the file its earlier name again, or a free variant of it, and returns that.
// Another file that has replaced it at the hidden name stays there, because it must not be
// taken for a document.
func (c *claimed) putBack() (entry, error) {
	return placeFile(c.at, c.from, c.still())
}

// still checks that no other file has the hidden name.
func (c *claimed) still() lastCheck {
	return lastCheck{files: func() error { return c.at.is(c.info) }}
}

// tempCopy is a copy of a document that was made by copyToTemp.
type tempCopy struct {
	file  *os.File    // open for reading from its start
	at    entry       // its name: a hidden one until place succeeds
	sum   Sum         // of what was read from the document
	parts []Sum       // see Ref
	info  fs.FileInfo // of the file at the hidden name when verify read it
	block writeBlock
}

// copyToTemp copies in into a new hidden temporary file in dir. It reads all of in
// without moving its read position. Where the system allows it, no other program can
// write to the copy until release is called.
//
// If ref is not nil, only content that it knows is written, whatever happens to in
// meanwhile. The error is ErrMoved if in has another one.
func copyToTemp(in *os.File, dir *folder, ref *Ref) (*tempCopy, error) {
	info, err := in.Stat()
	if err != nil {
		return nil, err
	}

	atStep("creating")
	out, at, err := createTemp(dir)
	if err != nil {
		return nil, err
	}
	atStep("created")

	copied := &tempCopy{at: at}
	// Opened before the mode is set, which may not allow reading.
	copied.file, err = at.openShared()
	if err == nil {
		err = sameFile(out, copied.file)
	}
	err = copyChanged(err)
	if err == nil {
		err = copied.write(out, in, ref)
	}
	// Permission preservation is required; a mode error fails the copy. The owner can be
	// another one than that of the document, and must be able to read the copy.
	if err == nil {
		err = out.Chmod(info.Mode().Perm() | 0400)
	}
	// A disk can report only now that it did not store the data.
	if err == nil {
		err = flush(out)
	}
	if err != nil {
		if copied.file != nil {
			_ = copied.file.Close()
		}
		at.discard(out)
		return nil, err
	}
	atStep("written")
	if err = out.Close(); err == nil {
		atStep("closed")
		// Timestamp preservation is best effort after the required mode update.
		if own, err := copied.file.Stat(); err == nil && at.is(own) == nil {
			_ = dir.root.Chtimes(at.name, time.Now(), info.ModTime())
		}
		err = copyChanged(copied.keepWritersOut())
	}
	if err != nil {
		copied.discard()
		return nil, err
	}
	atStep("copied")
	return copied, nil
}

// copyChanged makes err ErrChanged if the hidden copy is gone or another file. That says
// nothing about the document, which can be copied again.
func copyChanged(err error) error {
	if errors.Is(err, ErrMoved) || errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("the hidden copy: %w: %v", ErrChanged, err)
	}
	return err
}

// partSize is how much of a document is in memory while it is copied.
const partSize = 1 << 20

// write writes the content of in to out, and sets the checksums. If ref is not nil, it
// checks each part in memory, where no other program can change it, before it writes it.
func (c *tempCopy) write(out, in *os.File, ref *Ref) error {
	content, hash, buf := io.NewSectionReader(in, 0, math.MaxInt64), sha256.New(), make([]byte, partSize)
	for {
		atStep("part")
		n, err := io.ReadFull(content, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		if n > 0 {
			part := Sum(sha256.Sum256(buf[:n]))
			if ref != nil && (len(c.parts) == len(ref.parts) || part != ref.parts[len(c.parts)]) {
				return fmt.Errorf("%s has another content: %w", in.Name(), ErrMoved)
			}
			c.parts = append(c.parts, part)
			_, _ = hash.Write(buf[:n]) // never fails
			if _, err := out.Write(buf[:n]); err != nil {
				return err
			}
		}
		if err != nil { // the end
			hash.Sum(c.sum[:0])
			if ref != nil && c.sum != ref.sum {
				return fmt.Errorf("%s has another content: %w", in.Name(), ErrMoved)
			}
			return nil
		}
	}
}

// keepWritersOut starts to keep other programs from writing to the copy, where the
// system allows that. The error is ErrInUse if one already can.
func (c *tempCopy) keepWritersOut() error {
	file, err := c.at.reopen(c.file)
	if err != nil {
		return err
	}
	if file != c.file {
		if err := sameFile(file, c.file); err != nil {
			_ = file.Close()
			return err
		}
		_ = c.file.Close()
		c.file = file
	}
	// A process that was being started when the copy was closed for writing, such as the one
	// for a notification, has it open too until it runs its own program.
	for wait := time.Millisecond; ; wait *= 2 {
		c.block, err = blockWriters(c.file)
		if !errors.Is(err, ErrInUse) {
			return nil // unlike the original, the copy can be on any file system
		}
		if wait > leaseWait {
			return err
		}
		time.Sleep(wait)
	}
}

// release lets other programs write to the copy.
func (c *tempCopy) release() { c.block.release() }

// discard removes the copy, but no other file that has its name by now.
func (c *tempCopy) discard() { c.at.discard(c.file) }

// place gives the copy its final name. The error is ErrChanged if it does not have the
// content of the document right before that, or that of last, see placeFile.
func (c *tempCopy) place(dst entry, last lastCheck) error {
	c.info = nil
	// The copy is read before the listing of last, because on some file systems nothing else shows
	// that the original got another name. What changes the copy after that shows in isVerified,
	// except for a write through a memory mapping on a few of them. That look comes after the one
	// at the original, which can be on a slow share: the copy is what gets the name.
	placed, err := placeFile(c.at, dst, lastCheck{long: c.verify}.and(last).and(lastCheck{files: c.isVerified}))
	if err == nil {
		c.at = placed
	}
	return copyChanged(err)
}

// verify returns ErrChanged unless the file at the name of the copy has the content of the
// document. If writers are kept out, it only reads the file again if isVerified would return
// errAgain: a change of the times alone is no error, but only the content can show that.
// Otherwise it always does, because one that has the file mapped into memory can change it
// without a trace.
func (c *tempCopy) verify() error {
	if c.info != nil && c.block.held() {
		if info, err := c.at.lstat(); err != nil || unchanged(info, c.info) {
			return err
		}
	}
	var err error
	if c.info, err = readSum(c.at, c.sum, !c.block.held()); err != nil {
		if _, replaced := c.look(); replaced != nil {
			return replaced // the reason, for example if nobody can read the other file
		}
	}
	atStep("verified")
	return err
}

// look describes the file at the name of the copy. It returns ErrChanged if that is not the open
// one, even with the same content: a program could still change the one that is open here, which
// is the one to ingest.
func (c *tempCopy) look() (fs.FileInfo, error) {
	own, err := c.file.Stat()
	if err != nil {
		return nil, err
	}
	atStep("described")
	// This comes last, and everything is compared with it, so that nothing it shows is missed.
	info, err := c.at.lstat()
	if err != nil {
		return nil, err
	}
	if !sameIdentity(own, info) {
		return nil, fmt.Errorf("%s was replaced: %w", c.at.path(), ErrChanged)
	}
	return info, nil
}

// isVerified returns errAgain if anything about the file has changed since verify read it.
func (c *tempCopy) isVerified() error {
	info, err := c.look()
	if err != nil {
		return err
	}
	if !unchanged(info, c.info) {
		return errAgain
	}
	return c.block.check()
}

// checkPlaced makes sure that the open file is the one at the final name, with the
// content of the document: another program, such as a sync client, can have changed or
// replaced it right before it got that name. If there is no file, nothing shows which one
// was there, so that is an error too.
func (c *tempCopy) checkPlaced() error {
	if err := c.block.check(); err != nil {
		return err
	}
	info, err := c.at.lstat()
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s was moved on or removed at once: %w", c.at.path(), ErrChanged)
	}
	if err != nil {
		return err
	}
	// A program that has mapped the file into memory can change it without changing the
	// times.
	same := sameIdentity(info, c.info)
	if !same { // some file systems change the identity on a rename, also that of the open file
		own, err := c.file.Stat()
		if err != nil {
			return err
		}
		same = sameIdentity(info, own)
	}
	if same && c.block.held() && info.Size() == c.info.Size() && info.ModTime().Equal(c.info.ModTime()) {
		// It can have been written again before writers were kept out.
		if err := storeOpen(c.file); err != nil {
			return err
		}
		return c.block.check()
	}
	if !info.Mode().IsRegular() || info.Size() != c.info.Size() {
		return fmt.Errorf("%s: %w", c.at.path(), ErrChanged)
	}
	if same {
		if !info.ModTime().Equal(c.info.ModTime()) {
			// By name too, for file systems where identities do not differ.
			if err := checkSum(c.at, c.sum, false); err != nil {
				return err
			}
		}
		return checkStored(c.file, c.sum)
	}
	// On others, the open file keeps the earlier identity.
	if !canStoreOpen {
		return fmt.Errorf("%s was replaced: %w", c.at.path(), ErrChanged)
	}
	atStep("opening moved")
	placed := tempCopy{at: c.at, sum: c.sum}
	if placed.file, err = c.at.openShared(); err != nil {
		return copyChanged(err)
	}
	// Before the earlier file is closed, so that there is always one that keeps writers out.
	err = copyChanged(placed.keepWritersOut())
	if err == nil {
		atStep("comparing")
		err = checkStored(placed.file, c.sum)
	}
	if err != nil {
		placed.release()
		_ = placed.file.Close()
		return err
	}
	c.release()
	_ = c.file.Close()
	c.file, c.block = placed.file, placed.block
	return nil
}

// checkStored is checkOpen for a copy that another program can have written or replaced
// since it was written to disk, even with the same content.
func checkStored(file *os.File, sum Sum) error {
	if err := storeOpen(file); err != nil {
		return err
	}
	return checkOpen(file, sum)
}

// sameFile returns ErrMoved unless a and b are the same file.
func sameFile(a, b *os.File) error {
	infoA, errA := a.Stat()
	infoB, errB := b.Stat()
	if err := errors.Join(errA, errB); err != nil {
		return err
	}
	if !sameIdentity(infoA, infoB) {
		return fmt.Errorf("%s: %w", a.Name(), ErrMoved)
	}
	return nil
}

// createTemp creates a new owner-only hidden file in dir.
func createTemp(dir *folder) (*os.File, entry, error) {
	for range maxAttempts {
		tmp := entry{dir, hiddenName()}
		f, err := dir.root.OpenFile(tmp.name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return f, tmp, err
	}
	return nil, entry{}, fmt.Errorf("creating temporary file in %s: too many collisions", dir.path)
}

const hiddenPrefix = ".paperflow-"

// hiddenName returns a new hidden file name that no other file has. The ".tmp"
// extension keeps Paperless-ngx from consuming the file.
func hiddenName() string {
	return hiddenPrefix + rand.Text() + ".tmp"
}

var errNoFreeName = errors.New("no free destination name")

// errNameLost reports that the empty file that took a name is gone, see renameChecked.
var errNameLost = fmt.Errorf("another program took the empty file: %w", fs.ErrExist)

// maxLost bounds how many empty files placeFile makes if another program takes each one.
const maxLost = 10

// ErrInUse reports that another program has the file open in a way that keeps it
// from being moved: on Windows in most cases, on Linux if it can write to a file
// that has to be copied to another file system. Nothing was changed.
var ErrInUse = errors.New("in use by another program")

// reportInUse makes err ErrInUse if that is why anything failed: on Windows, any use of a
// file fails while another program has it open for itself.
func reportInUse(err *error) {
	if inUse(*err) && !errors.Is(*err, ErrInUse) {
		*err = fmt.Errorf("%w: %w", ErrInUse, *err)
	}
}

// ErrPlaced reports that the copy of a file has its final name, but was changed or taken by
// another program at once, or could not be checked or written to disk. The original stays.
// Another attempt would make another copy, without end if the same happens each time.
var ErrPlaced = errors.New("the sorted copy was changed at once, or could not be checked or written to disk")

// ErrMoved reports that a path no longer names the file that was opened there.
var ErrMoved = errors.New("no longer the file that was opened")

// ErrDirUnknown reports that the directory of the original could not be examined.
// Nothing was changed.
var ErrDirUnknown = errors.New("cannot examine the directory")

// ErrChanged reports that a file changed or was replaced while it was copied.
// It was not moved. The change may not cause an event for a watcher, for example
// if only a time was set.
var ErrChanged = errors.New("changed while it was copied")

// placeFile renames src to the first name derived from dst that does not exist and
// returns that name. A rename keeps Paperless-ngx's inotify consumer informed
// (IN_MOVED_TO), unlike a hard link.
//
// last must show that src is the file to place. It is checked before the name is taken at dst,
// where that takes an empty file, and once more as the last thing before the rename.
func placeFile(src, dst entry, last lastCheck) (entry, error) {
	placeMu.Lock()
	defer placeMu.Unlock()

	ts, lost := time.Now().Unix(), 0
	for n := range maxAttempts {
		free := entry{dst.dir, candidate(dst.name, ts, n)}
		if _, err := free.lstat(); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return entry{}, err
		}
		if err := last.run(); err != nil {
			return entry{}, err
		}
		atStep("placing")
		err := rename(src, free, last)
		if errors.Is(err, errNameLost) {
			if lost++; lost == maxLost {
				return entry{}, fmt.Errorf("%w: %v", ErrInUse, err)
			}
		}
		if errors.Is(err, fs.ErrExist) {
			continue // created meanwhile
		}
		if inUse(err) {
			return entry{}, fmt.Errorf("%w: %w", ErrInUse, err)
		}
		return free, err
	}
	return entry{}, fmt.Errorf("%w for %s after %d attempts", errNoFreeName, dst.path(), maxAttempts)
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
