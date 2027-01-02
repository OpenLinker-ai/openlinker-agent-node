//go:build windows

package readonly

import "os"

func holdFolder(string) (*os.File, error) { return nil, errConfig }
