package sessionsandbox

import "golang.org/x/sys/unix"

func swapNames(first, second string) error {
	return unix.RenamexNp(first, second, unix.RENAME_SWAP)
}
