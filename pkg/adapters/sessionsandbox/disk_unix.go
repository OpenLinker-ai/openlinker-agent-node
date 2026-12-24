//go:build darwin || linux

package sessionsandbox

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	statBlockBytes    = 512
	maxDirectoryDepth = 1000
	scarceFileShare   = 20
	usualBytesPerFile = 16 << 10
	listPermissions   = fs.FileMode(0o500)
	permissionBits    = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
)

type diskWalk struct {
	ctx       context.Context
	threshold uint64
	usage     diskUsage
}

func measureSession(ctx context.Context, threshold uint64, control, temporary *os.Root) (diskUsage, error) {
	return measure(ctx, threshold, storedInside(control, dataName), func(walk *diskWalk) error { return walk.entries(temporary, 0) })
}

func measure(ctx context.Context, threshold uint64, places ...func(*diskWalk) error) (diskUsage, error) {
	walk := &diskWalk{ctx: ctx, threshold: threshold, usage: diskUsage{large: map[fileIdentity]uint64{}}}
	for _, add := range places {
		if err := add(walk); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return diskUsage{}, err
		}
	}
	return walk.usage, nil
}

func storedInside(parent *os.Root, name string) func(*diskWalk) error {
	return func(walk *diskWalk) error { return walk.directory(parent, name, 0) }
}

func (walk *diskWalk) entries(directory *os.Root, depth int) error {
	if depth > maxDirectoryDepth {
		return errors.New("directories are nested too deeply to be measured")
	}
	listing, err := directory.Open(".")
	if err != nil {
		return err
	}
	defer listing.Close()
	for {
		names, err := listing.Readdirnames(namesAtOnce)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, name := range names {
			if err := walk.entry(directory, name, depth); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
}

func (walk *diskWalk) entry(parent *os.Root, name string, depth int) error {
	if err := walk.ctx.Err(); err != nil {
		return err
	}
	info, err := parent.Lstat(name)
	if errors.Is(err, fs.ErrPermission) {
		clearProtectionInside(parent, name)
		info, err = parent.Lstat(name)
	}
	if err != nil {
		return err
	}
	if err := walk.count(parent, name, info); err != nil || !info.IsDir() {
		return err
	}
	return walk.directory(parent, name, depth+1)
}

func (walk *diskWalk) directory(parent *os.Root, name string, depth int) error {
	directory, relock, err := openLocked(parent, name)
	if errors.Is(err, fs.ErrPermission) {
		clearProtectionInside(parent, name)
		directory, relock, err = openLocked(parent, name)
	}
	if err != nil {
		return err
	}
	defer relock()
	defer directory.Close()
	return walk.entries(directory, depth)
}

func (walk *diskWalk) count(parent *os.Root, name string, info fs.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("file allocation is unavailable")
	}
	allocated, names := uint64(max(stat.Blocks, 0))*statBlockBytes, uint64(1)
	if !info.IsDir() {
		names = max(names, uint64(stat.Nlink))
	}
	walk.usage.total += allocated / names
	if allocated > walk.threshold {
		walk.usage.large[fileIdentity{device: uint64(stat.Dev), inode: stat.Ino, born: birthTime(parent, name, stat)}] = allocated
	}
	return nil
}

func openLocked(parent *os.Root, name string) (directory *os.Root, relock func(), err error) {
	if relock, err = unlock(parent, name); err != nil {
		return nil, nil, err
	}
	if directory, err = openDirectory(parent, name); err != nil {
		relock()
		return nil, nil, err
	}
	return directory, relock, nil
}

func unlock(parent *os.Root, name string) (relock func(), err error) {
	locked, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !locked.IsDir() {
		return nil, &fs.PathError{Op: "unlock", Path: name, Err: syscall.ENOTDIR}
	}
	if locked.Mode()&listPermissions == listPermissions {
		return func() {}, nil
	}
	mode := locked.Mode() & permissionBits
	if err := parent.Chmod(name, mode|listPermissions); err != nil {
		return nil, err
	}
	unlocked, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	return func() {
		if current, err := parent.Lstat(name); err == nil && unchanged(unlocked, current) {
			_ = parent.Chmod(name, mode)
		}
	}, nil
}

func unchanged(before, after fs.FileInfo) bool {
	first, known := before.Sys().(*syscall.Stat_t)
	second, comparable := after.Sys().(*syscall.Stat_t)
	return known && comparable && os.SameFile(before, after) && before.Mode() == after.Mode() && changeTime(first) == changeTime(second)
}

func smallestFreeSpace(paths ...string) (uint64, error) {
	smallest := uint64(math.MaxUint64)
	for _, path := range paths {
		var stat unix.Statfs_t
		if err := unix.Statfs(path, &stat); err != nil {
			return 0, err
		}
		smallest = min(smallest, freeSpace(stat))
	}
	return smallest, nil
}

func freeSpace(stat unix.Statfs_t) uint64 {
	free := uint64(stat.Bavail) * uint64(stat.Bsize)
	if countsFreeFiles(stat) && stat.Ffree <= stat.Files/scarceFileShare {
		free = min(free, stat.Ffree*usualBytesPerFile)
	}
	return free
}
