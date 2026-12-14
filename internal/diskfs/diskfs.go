// Package diskfs reads a filesystem's size the way df does.
package diskfs

import "syscall"

// Space is the bytes a filesystem has: Free is what a normal user can still write (Bavail), Total is the whole size, Used is df's Used.
type Space struct{ Free, Total, Used uint64 }

// FromStatfs converts a Statfs_t. On Linux f_blocks, f_bfree and f_bavail count f_frsize units, not f_bsize (the preferred I/O size, which
// can be far larger). coreutils df uses Frsize when it is not zero, else Bsize; so does this.
func FromStatfs(fs *syscall.Statfs_t) Space {
	unit := uint64(fs.Frsize)
	if unit == 0 {
		unit = uint64(fs.Bsize)
	}
	used := uint64(0)
	if fs.Blocks > fs.Bfree {
		used = (fs.Blocks - fs.Bfree) * unit
	}
	return Space{Free: fs.Bavail * unit, Total: fs.Blocks * unit, Used: used}
}

// Of reads the filesystem that holds path.
func Of(path string) (Space, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return Space{}, err
	}
	return FromStatfs(&fs), nil
}

// FreeTotal is Of in the shape the hub's Free hooks take.
func FreeTotal(path string) (free, total uint64, err error) {
	s, err := Of(path)
	return s.Free, s.Total, err
}
