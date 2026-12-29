package fileops

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// writeBlock keeps other programs from opening a file for writing. It has no
// effect where leases are not available: on some network and FUSE file systems,
// and for a file of another user.
type writeBlock struct {
	file *os.File // nil without a lease
}

// Replaced in tests.
var (
	useLeases = true
	fstatfs   = unix.Fstatfs
)

// blockWriters makes other programs wait when they open file for writing. The
// error is ErrInUse if one already has it open, or has a writable memory mapping
// of it.
//
// A file on OverlayFS is refused: a mapping whose file was closed is missed
// there, and nothing else shows it. So is a file whose file system is unknown.
func blockWriters(file *os.File) (writeBlock, error) {
	fsType, err := fileSystem(file)
	if err != nil {
		return writeBlock{}, fmt.Errorf("checking the file system of %s: %w", file.Name(), err)
	}
	if fsType == unix.OVERLAYFS_SUPER_MAGIC {
		return writeBlock{}, fmt.Errorf("%s is on OverlayFS, where another program could change it unnoticed: cannot move it to another file system", file.Name())
	}
	if !useLeases {
		return writeBlock{}, nil
	}
	_, err = unix.FcntlInt(file.Fd(), unix.F_SETLEASE, unix.F_RDLCK)
	if err == nil {
		return writeBlock{file}, nil
	}
	if errors.Is(err, unix.EAGAIN) && !leaseNeedsServer(fsType) {
		return writeBlock{}, fmt.Errorf("%s: %w", file.Name(), ErrInUse)
	}
	return writeBlock{}, nil
}

// fileSystem returns the type of the file system that file is on.
func fileSystem(file *os.File) (uint32, error) {
	var stat unix.Statfs_t
	for {
		err := fstatfs(int(file.Fd()), &stat)
		if !errors.Is(err, unix.EINTR) {
			return uint32(stat.Type), err
		}
	}
}

// leaseNeedsServer reports whether a network file system only grants a lease if
// its server cooperates. It refuses one with the same error as for a file that is
// being written.
func leaseNeedsServer(fsType uint32) bool {
	return fsType == unix.NFS_SUPER_MAGIC || isSMB(fsType)
}

func isSMB(fsType uint32) bool {
	switch fsType {
	case unix.SMB_SUPER_MAGIC, unix.CIFS_SUPER_MAGIC, unix.SMB2_SUPER_MAGIC:
		return true
	}
	return false
}

// check returns ErrChanged if a program is waiting to write to the file. The
// kernel lets it continue after a while (/proc/sys/fs/lease-break-time).
func (b writeBlock) check() error {
	if b.file == nil {
		return nil
	}
	lease, err := unix.FcntlInt(b.file.Fd(), unix.F_GETLEASE, 0)
	if err != nil {
		return err
	}
	if lease != unix.F_RDLCK {
		return fmt.Errorf("%s: another program is about to write to it: %w", b.file.Name(), ErrChanged)
	}
	return nil
}

// held reports whether other programs are kept out.
func (b writeBlock) held() bool { return b.file != nil }

// release lets other programs write to the file again. Closing the file does so
// too.
func (b writeBlock) release() {
	if b.file != nil {
		_, _ = unix.FcntlInt(b.file.Fd(), unix.F_SETLEASE, unix.F_UNLCK)
	}
}
