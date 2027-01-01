//go:build darwin || linux

package sessionsandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const levelsPerChain = 100

func stackDirectories(t *testing.T, path string, chains int) {
	t.Helper()
	directory, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer directory.Close()
	chain := "new" + strings.Repeat("/d", levelsPerChain-1)
	for index := range chains {
		err := directory.MkdirAll(chain, 0o700)
		if index > 0 {
			err = errors.Join(err, directory.Rename("d", chain+"/d"))
		}
		if err := errors.Join(err, directory.Rename("new", "d")); err != nil {
			t.Fatal(err)
		}
	}
}

func removePath(t *testing.T, path string) error {
	t.Helper()
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	return removeInside(parent, filepath.Base(path))
}

func allowOpenFiles(t *testing.T, count uint64) {
	t.Helper()
	var before unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &before); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: count, Max: before.Max}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &before); err != nil {
			t.Error(err)
		}
	})
}

func TestDeeplyNestedDirectoriesAreRemovedQuicklyWithFewOpenFiles(t *testing.T) {
	c := configForTest(t)
	session, err := OpenClient(context.Background(), c, "nested")
	if err != nil {
		t.Fatal(err)
	}
	stackDirectories(t, session.Temp(), 50)
	if err := os.WriteFile(filepath.Join(session.Temp(), strings.Repeat("d/", 150), "file"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(session.Temp(), strings.Repeat("d/", 150)), 0); err != nil {
		t.Fatal(err)
	}
	allowOpenFiles(t, 256)
	begun := time.Now()
	if err := session.Close(); err != nil || exists(session.temporary.path) {
		t.Errorf("nested directories survived: %v", err)
	}
	if took := time.Since(begun); took > 20*time.Second {
		t.Errorf("a nested directory kept the order open for %v", took)
	}
}

func TestLockedDirectoriesBehindVeryLongPathsAreRemoved(t *testing.T) {
	top := filepath.Join(t.TempDir(), "top")
	if err := os.Mkdir(top, 0o700); err != nil {
		t.Fatal(err)
	}
	nestDirectories(t, top, strings.Repeat("n", 200), 25, func(deepest *os.Root) error {
		return errors.Join(deepest.MkdirAll("locked/inner", 0o700), deepest.WriteFile("locked/file", nil, 0o400), deepest.Chmod("locked", 0))
	})
	if err := removePath(t, top); err != nil || exists(top) {
		t.Fatalf("a locked directory behind a long path survived: %v", err)
	}
}

func TestLargeDirectoriesAreRemovedCompletely(t *testing.T) {
	top := filepath.Join(t.TempDir(), "top")
	for index := range 5 * namesAtOnce {
		entry := filepath.Join(top, strconv.Itoa(index%2), strconv.Itoa(index))
		if err := errors.Join(os.MkdirAll(entry, 0o700), os.WriteFile(filepath.Join(entry, "file"), nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := removePath(t, top); err != nil || exists(top) {
		t.Fatalf("a large directory survived: %v", err)
	}
}

func TestADirectoryIsRemovedWhateverItsPermissions(t *testing.T) {
	for _, mode := range []os.FileMode{0, 0o300, 0o500, 0o600, 0o755} {
		top := filepath.Join(t.TempDir(), "top")
		inner := filepath.Join(top, "inner")
		if err := errors.Join(os.MkdirAll(inner, 0o700), os.WriteFile(filepath.Join(inner, "file"), nil, 0o400), os.WriteFile(filepath.Join(top, "file"), nil, 0o400), os.Chmod(inner, mode), os.Chmod(top, mode)); err != nil {
			t.Fatal(err)
		}
		if err := removePath(t, top); err != nil || exists(top) {
			t.Errorf("a directory with mode %v survived: %v", mode, err)
		}
	}
}

func TestRemovalGoesOnAfterAFailure(t *testing.T) {
	top := filepath.Join(t.TempDir(), "top")
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for turn := 0; ; turn++ {
			select {
			case <-stop:
				return
			default:
				busy := filepath.Join(top, strconv.Itoa(10+turn%2*10))
				_ = os.MkdirAll(busy, 0o700)
				_ = os.WriteFile(filepath.Join(busy, "file"), nil, 0o600)
			}
		}
	}()
	failures := 0
	for deadline := time.Now().Add(10 * time.Second); failures < 20 && time.Now().Before(deadline); {
		for index := range 40 {
			if err := os.MkdirAll(filepath.Join(top, strconv.Itoa(index), "inner"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := removePath(t, top); err == nil {
			continue
		}
		failures++
		for index := range 40 {
			if index != 10 && index != 20 && exists(filepath.Join(top, strconv.Itoa(index))) {
				t.Fatalf("directory %d was given up because of another one", index)
			}
		}
	}
	close(stop)
	<-stopped
	if failures == 0 {
		t.Fatal("no removal failed")
	}
}

func TestRemovingALinkLeavesItsTargetAlone(t *testing.T) {
	target := filepath.Join(t.TempDir(), "target")
	inner := filepath.Join(target, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	lockDirectory(t, inner, 0o300)
	top := filepath.Join(t.TempDir(), "top")
	if err := errors.Join(os.MkdirAll(filepath.Join(top, "locked"), 0o700), os.Symlink(target, filepath.Join(top, "locked", "link")), os.Symlink(target, filepath.Join(top, "link")), os.Chmod(filepath.Join(top, "locked"), 0)); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{link, top} {
		if err := removePath(t, path); err != nil || exists(path) {
			t.Fatalf("%s survived: %v", filepath.Base(path), err)
		}
	}
	requirePermissions(t, inner, 0o300)
}

func TestRemovingWhatIsGoneOrAFileIsNoFailure(t *testing.T) {
	parent := t.TempDir()
	file := filepath.Join(parent, "file")
	if err := os.WriteFile(file, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(parent, "absent")} {
		if err := removePath(t, path); err != nil || exists(path) {
			t.Fatalf("%s: %v", filepath.Base(path), err)
		}
	}
}

func TestRemovingStaysInsideWhileTheDirectoryIsSwapped(t *testing.T) {
	parent := t.TempDir()
	victim, session, link := filepath.Join(parent, "victim"), filepath.Join(parent, "session"), filepath.Join(parent, "link")
	precious := filepath.Join(victim, "precious")
	if err := errors.Join(os.Mkdir(victim, 0o755), os.Chmod(victim, 0o755), os.WriteFile(precious, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); attempts++ {
		if err := errors.Join(os.RemoveAll(session), os.RemoveAll(link), os.MkdirAll(filepath.Join(session, "inner"), 0o700), os.Symlink("victim", link)); err != nil {
			t.Fatal(err)
		}
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(stopped)
			for {
				select {
				case <-stop:
					return
				default:
					_ = swapNames(session, link)
				}
			}
		}()
		_ = removePath(t, session)
		close(stop)
		<-stopped
		requirePermissions(t, victim, 0o755)
		if !exists(precious) {
			t.Fatalf("a file outside of the session was removed at attempt %d", attempts)
		}
	}
	if attempts < 100 {
		t.Fatalf("only %d attempts", attempts)
	}
}
