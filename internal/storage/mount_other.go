//go:build !linux

package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

// LinuxMounter stub for non-Linux builds; use MockMounter on Windows/macOS.
type LinuxMounter struct {
	mountPoint string
}

func NewLinuxMounter(_, mountPoint, _ string) *LinuxMounter {
	return &LinuxMounter{mountPoint: mountPoint}
}

func (m *LinuxMounter) Mount(_ context.Context) (string, error) {
	return "", errors.New("LinuxMounter is only supported on Linux; run with --mock on Windows/macOS")
}

func (m *LinuxMounter) MountReadOnly(_ context.Context) (string, error) {
	return "", errors.New("LinuxMounter is only supported on Linux; run with --mock on Windows/macOS")
}

func (m *LinuxMounter) Trim(_ context.Context) error    { return nil }
func (m *LinuxMounter) Unmount(_ context.Context) error { return nil }
func (m *LinuxMounter) IsMounted() bool                 { return false }
func (m *LinuxMounter) MountPoint() string              { return m.mountPoint }
func (m *LinuxMounter) DiskUsage(path string) (UsageStats, error) {
	return GetDiskUsage(path)
}

func findLoopDevicesForImage(_ context.Context, _ string) []string { return nil }

// GetDiskUsage provides an approximate directory usage calculation on non-Linux dev hosts.
func GetDiskUsage(path string) (UsageStats, error) {
	var used uint64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			used += uint64(info.Size())
		}
		return nil
	})
	const mockCapacity uint64 = 128 * 1024 * 1024 * 1024 // 128 GiB virtual SD card
	free := mockCapacity
	if used < mockCapacity {
		free = mockCapacity - used
	} else {
		free = 0
	}
	pct := float64(used) / float64(mockCapacity) * 100.0
	return UsageStats{
		TotalBytes:  mockCapacity,
		UsedBytes:   used,
		FreeBytes:   free,
		UsedPercent: pct,
	}, nil
}
