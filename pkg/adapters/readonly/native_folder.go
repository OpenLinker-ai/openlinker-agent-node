package readonly

import (
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/OpenLinker-ai/openlinker-agent-node/pkg/adapters/providersession"
)

const abandonedFolderAge = time.Hour

var folderName = regexp.MustCompile(`^ol-v6-[0-9]+$`)

func sweepFolders() {
	base := os.TempDir()
	entries, err := os.ReadDir(base)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if folderName.MatchString(entry.Name()) {
			reclaimFolder(filepath.Join(base, entry.Name()))
		}
	}
}

func reclaimFolder(dir string) {
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() || !providersession.OwnedByCurrentUser(st) || time.Since(st.ModTime()) < abandonedFolderAge {
		return
	}
	held, err := holdFolder(dir)
	if err != nil {
		return
	}
	defer held.Close()
	if current, err := held.Stat(); err == nil && os.SameFile(st, current) {
		_ = os.RemoveAll(dir)
	}
}
