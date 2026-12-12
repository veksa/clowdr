//go:build !linux

package monitor

func DiskFree(string) (free, total int64, ok bool) { return 0, 0, false }

func SameDisk(a, b string) bool { return false }

func memAvailable() (avail, total int64, ok bool) { return 0, 0, false }

func swapFree() (free, total int64, ok bool) { return 0, 0, false }
