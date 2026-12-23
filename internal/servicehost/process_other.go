//go:build !darwin && !linux

package servicehost

const openNoFollow = 0

func ProcessAlive(int) bool {
	return false
}
