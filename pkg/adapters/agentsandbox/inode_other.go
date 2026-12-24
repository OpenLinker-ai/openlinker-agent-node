//go:build !unix

package agentsandbox

import "os"

func inode(os.FileInfo) string { return "" }
