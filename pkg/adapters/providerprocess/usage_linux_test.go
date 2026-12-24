package providerprocess

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMemoryIsWhatAProcessKeepsForItself(t *testing.T) {
	const (
		divided = "Rss: 9000 kB\nPss: 1000 kB\nPss_Dirty: 7 kB\nPss_Anon: 100 kB\nPss_File: 850 kB\nPss_Shmem: 50 kB\nSwap: 60 kB\nSwapPss: 30 kB\n"
		older   = "Rss: 9000 kB\nPss: 1000 kB\nSwap: 60 kB\nSwapPss: 30 kB\n"
		running = "Name:\tagent\nVmRSS:\t9000 kB\nRssAnon:\t200 kB\nRssFile:\t8740 kB\nRssShmem:\t60 kB\nVmSwap:\t40 kB\n"
		ended   = "Name:\tagent\nState:\tZ (zombie)\n"
	)
	for name, test := range map[string]struct {
		files map[string]string
		want  uint64
	}{
		"this kernel":         {files: map[string]string{"smaps_rollup": divided, "status": running}, want: 180},
		"older kernel":        {files: map[string]string{"smaps_rollup": older, "status": running}, want: 300},
		"without a summary":   {files: map[string]string{"status": running}, want: 300},
		"ended a moment ago":  {files: map[string]string{"status": ended}},
		"ended and collected": {},
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			for file, content := range test.files {
				if err := os.WriteFile(filepath.Join(directory, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			memory, err := linuxProcessMemory(directory)
			if test.want == 0 {
				if !processEnded(err) {
					t.Fatalf("an ended process uses %d bytes, error %v", memory, err)
				}
				return
			}
			if err != nil || memory != test.want<<10 {
				t.Fatalf("memory %d, error %v, want %d kB", memory, err, test.want)
			}
		})
	}
}
