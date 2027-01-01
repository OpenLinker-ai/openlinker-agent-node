//go:build !darwin && !linux

package servicehost

func configurePlatform(*Host) error {
	return nil
}
