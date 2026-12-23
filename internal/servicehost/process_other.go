//go:build !darwin && !linux

package servicehost

func ProcessAlive(int) bool {
	return false
}
