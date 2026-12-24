package appfiles

import "os"

func (lock *Lock) Current(path string) bool {
	present, err := os.Lstat(path)
	return err == nil && lock.Holds(present)
}

func (lock *Lock) Holds(file os.FileInfo) bool {
	if lock == nil || lock.file == nil {
		return false
	}
	held, err := lock.file.Stat()
	return err == nil && os.SameFile(held, file)
}
