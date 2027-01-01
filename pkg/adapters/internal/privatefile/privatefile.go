package privatefile

import (
	"crypto/rand"
	"os"
	"path/filepath"
)

const ownerOnly = 0o600

type Directory interface {
	OpenFile(name string, flag int, mode os.FileMode) (*os.File, error)
	Rename(from, to string) error
	Remove(name string) error
}

func Replace(directory Directory, name, prefix string, content []byte, ready func() error) error {
	temporary := filepath.Join(filepath.Dir(name), prefix+rand.Text()+".tmp")
	file, err := directory.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, ownerOnly)
	if err != nil {
		return err
	}
	if err = fill(file, content); err == nil {
		err = ready()
	}
	if err == nil {
		err = directory.Rename(temporary, name)
	}
	if err != nil {
		_ = directory.Remove(temporary)
	}
	return err
}

func fill(file *os.File, content []byte) error {
	defer file.Close()
	if err := file.Chmod(ownerOnly); err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}
