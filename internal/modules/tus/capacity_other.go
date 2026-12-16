//go:build !linux && !darwin

package tus

func statAvailableSpace(string) (int64, error) {
	return 0, errCapacityStatUnsupported
}
