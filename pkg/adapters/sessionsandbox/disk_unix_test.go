//go:build darwin || linux

package sessionsandbox

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func measureDirectories(ctx context.Context, threshold uint64, directories ...string) (diskUsage, error) {
	places := make([]func(*diskWalk) error, 0, len(directories))
	for _, directory := range directories {
		parent, err := os.OpenRoot(filepath.Dir(directory))
		if err != nil {
			return diskUsage{}, err
		}
		defer parent.Close()
		places = append(places, storedInside(parent, filepath.Base(directory)))
	}
	return measure(ctx, threshold, places...)
}

func lockDirectory(t *testing.T, path string, mode fs.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
}

func requirePermissions(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode() & permissionBits; got != want {
		t.Fatalf("%s now has %v, want %v", filepath.Base(path), got, want)
	}
}

func TestLockedDirectoriesAreCountedAndKeepTheirPermissions(t *testing.T) {
	for name, mode := range map[string]fs.FileMode{
		"no permission":                    0,
		"chmod -R 644":                     0o644,
		"files can be added but not found": 0o300,
		"names only":                       0o400,
		"no names":                         0o100,
		"with a sticky bit":                fs.ModeSticky | 0o200,
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(configForTest(t).Root, "session")
			outer := filepath.Join(root, "outer")
			inner := filepath.Join(outer, "inner")
			if err := os.MkdirAll(inner, 0o700); err != nil {
				t.Fatal(err)
			}
			writeBytes(t, filepath.Join(inner, "large"), 3*megabyte)
			writeBytes(t, filepath.Join(outer, "small"), megabyte)
			for _, directory := range []string{inner, outer, root} {
				lockDirectory(t, directory, mode)
			}
			for range 2 {
				usage, err := measureDirectories(context.Background(), 2*megabyte, root)
				if err != nil {
					t.Fatal(err)
				}
				if usage.total < 4*megabyte || usage.total > 5*megabyte || len(usage.large) != 1 {
					t.Fatalf("locked directories were measured wrongly: %+v", usage)
				}
			}
			for _, directory := range []string{root, outer, inner} {
				requirePermissions(t, directory, mode)
				if err := os.Chmod(directory, 0o700); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func nestDirectories(t *testing.T, path, name string, levels int, visit func(deepest *os.Root) error) {
	t.Helper()
	directory, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	for range levels {
		err := directory.Mkdir(name, 0o700)
		inner, openErr := directory.OpenRoot(name)
		if err := errors.Join(err, openErr, directory.Close()); err != nil {
			t.Fatal(err)
		}
		directory = inner
	}
	if err := errors.Join(visit(directory), directory.Close()); err != nil {
		t.Fatal(err)
	}
}

func TestFilesBehindVeryLongPathsAreCounted(t *testing.T) {
	root := t.TempDir()
	var usage diskUsage
	nestDirectories(t, root, strings.Repeat("n", 200), 25, func(deepest *os.Root) error {
		err := errors.Join(
			deepest.WriteFile("large", []byte(strings.Repeat("x", 3*megabyte)), 0o600),
			deepest.Mkdir("locked", 0o700),
			deepest.WriteFile("locked/small", []byte(strings.Repeat("x", megabyte)), 0o600),
			deepest.Chmod("locked", 0),
		)
		var measureErr error
		usage, measureErr = measureDirectories(context.Background(), 2*megabyte, root)
		return errors.Join(err, measureErr, deepest.Chmod("locked", 0o700))
	})
	if usage.total < 4*megabyte || usage.total > 5*megabyte || len(usage.large) != 1 {
		t.Fatalf("files behind long paths were measured wrongly: %+v", usage)
	}
	for file := range usage.large {
		if file.born == 0 {
			t.Fatal("the large file cannot be told from a later one")
		}
	}
}

func TestEveryFileOfALargeDirectoryIsCounted(t *testing.T) {
	root := t.TempDir()
	for index := range 5*namesAtOnce + 1 {
		writeBytes(t, filepath.Join(root, strconv.Itoa(index)), 1)
	}
	usage, err := measureDirectories(context.Background(), megabyte, root)
	if err != nil {
		t.Fatal(err)
	}
	if least := uint64(5*namesAtOnce+1) * 4096; usage.total < least || usage.total > 2*least {
		t.Fatalf("a large directory was measured wrongly: %d of about %d bytes", usage.total, least)
	}
}

func largeAllocations(t *testing.T) uint64 {
	t.Helper()
	sample := []metrics.Sample{{Name: "/gc/heap/allocs-by-size:bytes"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindFloat64Histogram {
		t.Fatal("the sizes of allocations are unknown")
	}
	sizes, total := sample[0].Value.Float64Histogram(), uint64(0)
	for index, count := range sizes.Counts {
		if sizes.Buckets[index] > 32<<10 {
			total += count
		}
	}
	return total
}

func TestMeasuringManyFilesNeedsLittleMemory(t *testing.T) {
	root := t.TempDir()
	directory, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	for index := range 5000 {
		if err := directory.Symlink("x", strconv.Itoa(index)); err != nil {
			t.Fatal(err)
		}
	}
	before := largeAllocations(t)
	if _, err := measureDirectories(context.Background(), megabyte, root); err != nil {
		t.Fatal(err)
	}
	if large := largeAllocations(t) - before; large > 0 {
		t.Fatalf("the memory needed grows with the number of files: %d large pieces", large)
	}
}

func TestAFileWithSeveralNamesCountsByItsShare(t *testing.T) {
	root, elsewhere := t.TempDir(), t.TempDir()
	writeBytes(t, filepath.Join(root, "file"), 3*megabyte)
	if err := errors.Join(os.Link(filepath.Join(root, "file"), filepath.Join(root, "second")), os.Link(filepath.Join(root, "file"), filepath.Join(elsewhere, "third"))); err != nil {
		t.Fatal(err)
	}
	usage, err := measureDirectories(context.Background(), 2*megabyte, root)
	if err != nil {
		t.Fatal(err)
	}
	if usage.total < 2*megabyte-1024 || usage.total > 2*megabyte+megabyte/2 || len(usage.large) != 1 {
		t.Fatalf("a file with several names was measured wrongly: %+v", usage)
	}
	for _, size := range usage.large {
		if size < 3*megabyte {
			t.Fatalf("the size of a file depends on its names: %d", size)
		}
	}
}

func TestFreeSpaceIncludesRoomForNewFiles(t *testing.T) {
	const gigabyte = 1024 * megabyte
	withoutNewFiles := map[string]uint64{"linux": 0, "darwin": 20 * gigabyte}
	for name, test := range map[string]struct {
		blocks, files, free uint64
		want                uint64
	}{
		"plenty of both":                        {blocks: 20 * gigabyte / 4096, files: 6_553_600, free: 6_000_000, want: 20 * gigabyte},
		"little space":                          {blocks: 100 * megabyte / 4096, files: 6_553_600, free: 6_000_000, want: 100 * megabyte},
		"hardly any new files":                  {blocks: 20 * gigabyte / 4096, files: 6_553_600, free: 6_400, want: 100 * megabyte},
		"a disk made for a few large files":     {blocks: 20 * gigabyte / 4096, files: 25_600, free: 20_000, want: 20 * gigabyte},
		"such a disk with hardly any new files": {blocks: 20 * gigabyte / 4096, files: 25_600, free: 640, want: 10 * megabyte},
		"no fixed number of files":              {blocks: 20 * gigabyte / 4096, want: 20 * gigabyte},
		"no new files at all":                   {blocks: 20 * gigabyte / 4096, files: 6_553_600, want: withoutNewFiles[runtime.GOOS]},
		"no new files on a tiny disk":           {blocks: 20 * gigabyte / 4096, files: 10, want: withoutNewFiles[runtime.GOOS]},
	} {
		t.Run(name, func(t *testing.T) {
			stat := unix.Statfs_t{Bsize: 4096, Files: test.files, Ffree: test.free}
			stat.Bavail = test.blocks
			if got := freeSpace(stat); got != test.want {
				t.Fatalf("free space is %d MB, want %d MB", got/megabyte, test.want/megabyte)
			}
		})
	}
}

func TestCountingStopsAtEndlesslyNestedDirectories(t *testing.T) {
	root := t.TempDir()
	nestDirectories(t, root, "d", maxDirectoryDepth+1, func(*os.Root) error { return nil })
	if _, err := measureDirectories(context.Background(), megabyte, filepath.Join(root, "d")); err != nil {
		t.Fatalf("the deepest supported tree was refused: %v", err)
	}
	if _, err := measureDirectories(context.Background(), megabyte, root); err == nil {
		t.Fatal("endlessly nested directories were reported as measured")
	}
}

func TestCountingNeverWaitsForAPipe(t *testing.T) {
	parent := t.TempDir()
	if err := unix.Mkfifo(filepath.Join(parent, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	opened := make(chan error, 1)
	go func() {
		directory, err := openDirectory(root, "pipe")
		if err != nil {
			opened <- nil
			return
		}
		opened <- errors.Join(errors.New("a pipe was opened as a directory"), directory.Close())
	}()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("opening a pipe never returned")
	}
}

func TestADirectoryThatCannotBeReadIsNotReportedAsMeasured(t *testing.T) {
	configForTest(t)
	for _, foreign := range []string{"/private/var/root", "/root"} {
		if _, err := os.Lstat(foreign); err != nil {
			continue
		}
		if _, err := os.ReadDir(foreign); !errors.Is(err, fs.ErrPermission) {
			t.Skipf("%s is readable here", foreign)
		}
		if _, err := measureDirectories(context.Background(), megabyte, foreign); err == nil {
			t.Fatal("a directory of somebody else was reported as measured")
		}
		return
	}
	t.Skip("this system has no directory of another user")
}

func TestPermissionsSetWhileADirectoryIsCountedWin(t *testing.T) {
	for name, test := range map[string]struct {
		change func(path string) error
		want   fs.FileMode
	}{
		"nothing changed":            {change: func(string) error { return nil }, want: 0o200},
		"repaired to the same value": {change: func(path string) error { return os.Chmod(path, 0o700) }, want: 0o700},
		"opened for everybody":       {change: func(path string) error { return os.Chmod(path, 0o755) }, want: 0o755},
		"locked completely":          {change: func(path string) error { return os.Chmod(path, 0) }, want: 0},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			path := filepath.Join(parent, "locked")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			lockDirectory(t, path, 0o200)
			root, err := os.OpenRoot(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			relock, err := unlock(root, "locked")
			if err != nil {
				t.Fatal(err)
			}
			requirePermissions(t, path, 0o700)
			time.Sleep(20 * time.Millisecond)
			if err := test.change(path); err != nil {
				t.Fatal(err)
			}
			relock()
			requirePermissions(t, path, test.want)
		})
	}
}

func TestCountingLockedDirectoriesStaysInsideTheSession(t *testing.T) {
	for name, target := range map[string]string{"the directory became a link": "swapped", "its parent became a link": filepath.Join("swapped", "inner")} {
		t.Run(name, func(t *testing.T) {
			outside, session := filepath.Join(t.TempDir(), "outside"), t.TempDir()
			if err := os.MkdirAll(filepath.Join(outside, "inner"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(session, "swapped")); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(session)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for _, directory := range []string{filepath.Join(outside, "inner"), outside} {
				lockDirectory(t, directory, 0o300)
			}
			if relock, err := unlock(root, target); err == nil {
				relock()
				t.Error("a directory outside of the session was unlocked")
			}
			for _, directory := range []string{outside, filepath.Join(outside, "inner")} {
				requirePermissions(t, directory, 0o300)
			}
		})
	}
}

func TestAReplacedSessionDirectoryIsNotFollowed(t *testing.T) {
	for name, mode := range map[string]fs.FileMode{"locked target": 0o300, "readable target": 0o755} {
		t.Run(name, func(t *testing.T) {
			outside, link := filepath.Join(t.TempDir(), "outside"), filepath.Join(t.TempDir(), "session")
			inner := filepath.Join(outside, "inner")
			if err := errors.Join(os.MkdirAll(inner, 0o700), os.Symlink(outside, link)); err != nil {
				t.Fatal(err)
			}
			lockDirectory(t, inner, 0o300)
			before, err := os.Lstat(inner)
			if err != nil {
				t.Fatal(err)
			}
			lockDirectory(t, outside, mode)
			if _, err := measureDirectories(context.Background(), megabyte, link); err == nil {
				t.Error("a link was measured as the session")
			}
			if _, err := openOwn(link); err == nil {
				t.Error("a link was opened as the session")
			}
			requirePermissions(t, outside, mode)
			if after, err := os.Lstat(inner); err != nil || !unchanged(before, after) {
				t.Errorf("a directory outside of the session was touched: %v", err)
			}
		})
	}
}

func TestFilesThatDisappearDoNotDisturbTheMeasurement(t *testing.T) {
	session := t.TempDir()
	for index := range 40 {
		kept := filepath.Join(session, strconv.Itoa(index))
		if err := os.Mkdir(kept, 0o700); err != nil {
			t.Fatal(err)
		}
		writeBytes(t, filepath.Join(kept, "file"), megabyte/40+1)
	}
	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for turn := 0; ; turn++ {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
				busy := filepath.Join(session, strconv.Itoa(10+turn%2*10), "busy")
				if err := errors.Join(os.MkdirAll(filepath.Join(busy, "deep"), 0o700), os.WriteFile(filepath.Join(busy, "deep", "file"), nil, 0o600), os.RemoveAll(busy)); err != nil {
					stopped <- err
					return
				}
			}
		}
	}()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if usage, err := measureDirectories(context.Background(), megabyte, session); err != nil || usage.total < megabyte {
			t.Errorf("a file that disappeared ended the measurement: %d bytes, %v", usage.total, err)
			break
		}
	}
	close(stop)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestMeasuringEndsWithTheOrder(t *testing.T) {
	session := t.TempDir()
	writeBytes(t, filepath.Join(session, "file"), 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := measureDirectories(ctx, megabyte, session); !errors.Is(err, context.Canceled) {
		t.Fatalf("the measurement went on after the order: %v", err)
	}
}

func TestMeasuringStaysInsideWhileDirectoriesAreSwapped(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(outside, "inner"), outside} {
		lockDirectory(t, directory, 0o300)
	}
	for name, nested := range map[string]string{"the session itself": "", "a directory inside": "nested"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			session := filepath.Join(parent, "session")
			swapped, link := filepath.Join(session, nested), filepath.Join(parent, "link")
			if err := errors.Join(os.MkdirAll(swapped, 0o700), os.Symlink(outside, link), os.Chmod(swapped, 0o200)); err != nil {
				t.Fatal(err)
			}
			stop, stopped := make(chan struct{}), make(chan error, 1)
			go func() {
				for {
					select {
					case <-stop:
						stopped <- nil
						return
					default:
						if err := swapNames(swapped, link); err != nil {
							stopped <- err
							return
						}
						if info, err := os.Lstat(swapped); err == nil && info.IsDir() {
							_ = os.Chmod(swapped, 0o200)
						}
					}
				}
			}()
			for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
				_, _ = measureDirectories(context.Background(), megabyte, session)
			}
			close(stop)
			if err := <-stopped; err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{swapped, link} {
				if info, err := os.Lstat(path); err == nil && info.IsDir() {
					_ = os.Chmod(path, 0o700)
				}
			}
			requirePermissions(t, outside, 0o300)
			_ = os.Chmod(outside, 0o700)
			requirePermissions(t, filepath.Join(outside, "inner"), 0o300)
			_ = os.Chmod(outside, 0o300)
		})
	}
}

func TestACommandMayLockItsDirectoriesButNotHideFiles(t *testing.T) {
	session := limitedSession(t, Limits{MaxDiskBytes: 4 * megabyte})
	guard := session.newGuard()
	guard.timing.disk = time.Millisecond
	measure, measured := guard.probes.disk, make(chan struct{}, 1000)
	guard.probes.disk = func(ctx context.Context) (diskUsage, error) {
		defer func() {
			select {
			case measured <- struct{}{}:
			default:
			}
		}()
		return measure(ctx)
	}
	ctx, err := guard.start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Stop()
	hidden := filepath.Join(session.Workspace(), "hidden")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{hidden, session.Workspace(), session.Temp()} {
		lockDirectory(t, directory, 0o300)
	}
	for range 5 * guardFailureLimit {
		select {
		case <-measured:
		case <-ctx.Done():
			t.Fatalf("a locked directory stopped the order: %v", context.Cause(ctx))
		case <-time.After(10 * time.Second):
			t.Fatal("the session is no longer measured")
		}
	}
	writeBytes(t, filepath.Join(hidden, "growing"), 6*megabyte)
	awaitLimit(t, ctx, ResourceDisk)
}

func TestDirectoryUsageCountsOnlyWhatTheSessionStores(t *testing.T) {
	root := configForTest(t).Root
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, filepath.Join(outside, "large"), 4*megabyte)
	writeBytes(t, filepath.Join(root, "nested", "own"), 2*megabyte)
	if err := os.Link(filepath.Join(root, "nested", "own"), filepath.Join(root, "again")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "large"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "directory-link")); err != nil {
		t.Fatal(err)
	}
	sparse, err := os.Create(filepath.Join(root, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(sparse.Truncate(512*megabyte), sparse.Close()); err != nil {
		t.Fatal(err)
	}
	usage, err := measureDirectories(context.Background(), megabyte, root, filepath.Join(root, "absent"))
	if err != nil {
		t.Fatal(err)
	}
	if usage.total < 2*megabyte || usage.total > 3*megabyte || len(usage.large) != 1 {
		t.Fatalf("usage follows links, counts twice or counts holes: %+v", usage)
	}
	for file, size := range usage.large {
		if size < 2*megabyte || size > 3*megabyte || file.born == 0 {
			t.Fatalf("the large file is described wrongly: %+v %d", file, size)
		}
	}
	if usage, err := measureDirectories(context.Background(), 3*megabyte, root); err != nil || len(usage.large) != 0 {
		t.Fatalf("a small file is called large: %+v %v", usage, err)
	}
}
