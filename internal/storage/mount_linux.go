//go:build linux

package storage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
)

// LinuxMounter performs MBR partition-aware loop attachment (`losetup -P`),
// filesystem probing (`blkid`), `fsck -p`, mounting, and `fstrim` space reclamation.
type LinuxMounter struct {
	mu         sync.Mutex
	imagePath  string
	mountPoint string
	filesystem string
	loopDev    string
	mounted    bool
}

func NewLinuxMounter(imagePath, mountPoint, filesystem string) *LinuxMounter {
	if filesystem == "" {
		filesystem = "vfat"
	}
	return &LinuxMounter{
		imagePath:  imagePath,
		mountPoint: mountPoint,
		filesystem: filesystem,
	}
}

func (m *LinuxMounter) MountPoint() string {
	return m.mountPoint
}

func (m *LinuxMounter) IsMounted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounted || isMountPointActive(m.mountPoint)
}

func (m *LinuxMounter) Mount(ctx context.Context) (string, error) {
	return m.mountWithMode(ctx, false)
}

func (m *LinuxMounter) MountReadOnly(ctx context.Context) (string, error) {
	return m.mountWithMode(ctx, true)
}

func (m *LinuxMounter) mountWithMode(ctx context.Context, readOnly bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if isMountPointActive(m.mountPoint) {
		m.mounted = true
		return m.mountPoint, nil
	}

	if err := os.MkdirAll(m.mountPoint, 0o755); err != nil {
		return "", fmt.Errorf("mkdir mount point: %w", err)
	}

	// Attach loop device with partition table scan (-P) so MBR-partitioned images expose <loop>p1
	loopOut, err := exec.CommandContext(ctx, "losetup", "--show", "-f", "-P", m.imagePath).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("losetup %s failed: %w (%s)", m.imagePath, err, strings.TrimSpace(string(loopOut)))
	}
	loopDev := strings.TrimSpace(string(loopOut))
	targetDev := loopDev
	if _, err := os.Stat(loopDev + "p1"); err == nil {
		targetDev = loopDev + "p1"
	}

	// Auto-detect actual filesystem (Tesla may reformat to exfat or vfat in-car)
	fsType := probeFilesystem(ctx, targetDev, m.filesystem)

	// Best-effort auto-repair before mounting (works for both vfat & exfat with -p)
	_ = exec.CommandContext(ctx, "fsck", targetDev, "--", "-p").Run()

	opts := "rw,noatime"
	if readOnly {
		opts = "ro,noatime"
	}
	args := []string{"-o", opts, targetDev, m.mountPoint}
	if fsType != "" {
		args = append([]string{"-t", fsType}, args...)
	}
	out, err := exec.CommandContext(ctx, "mount", args...).CombinedOutput()
	if err != nil {
		_ = exec.CommandContext(ctx, "losetup", "-d", loopDev).Run()
		return "", fmt.Errorf("mount %s (%s) -> %s failed: %w (%s)", targetDev, fsType, m.mountPoint, err, strings.TrimSpace(string(out)))
	}

	m.loopDev = loopDev
	m.mounted = true
	return m.mountPoint, nil
}

// Trim runs fstrim on the mounted image to punch holes in XFS/sparse backing files,
// reclaiming CoW snapshot blocks and reducing SD card wear.
func (m *LinuxMounter) Trim(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.mounted && !isMountPointActive(m.mountPoint) {
		return nil
	}
	return exec.CommandContext(ctx, "fstrim", m.mountPoint).Run()
}

func (m *LinuxMounter) Unmount(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if isMountPointActive(m.mountPoint) {
		_ = exec.CommandContext(ctx, "sync").Run()
		if out, err := exec.CommandContext(ctx, "umount", m.mountPoint).CombinedOutput(); err != nil {
			// Fallback to lazy unmount so dead handles never block re-attaching USB to Tesla
			if lErr := exec.CommandContext(ctx, "umount", "-l", m.mountPoint).Run(); lErr != nil {
				return fmt.Errorf("umount %s failed: %w (%s)", m.mountPoint, err, strings.TrimSpace(string(out)))
			}
		}
	}

	if m.loopDev != "" {
		_ = exec.CommandContext(ctx, "losetup", "-d", m.loopDev).Run()
		m.loopDev = ""
	}

	m.mounted = false
	return nil
}

func (m *LinuxMounter) DiskUsage(path string) (UsageStats, error) {
	if path == "" {
		path = m.mountPoint
	}
	return GetDiskUsage(path)
}

func probeFilesystem(ctx context.Context, dev, fallback string) string {
	out, err := exec.CommandContext(ctx, "blkid", "-o", "value", "-s", "TYPE", dev).Output()
	if err == nil {
		if t := strings.TrimSpace(string(out)); t != "" {
			return t
		}
	}
	return fallback
}

func isMountPointActive(target string) bool {
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[1] == target {
			return true
		}
	}
	return false
}

func GetDiskUsage(path string) (UsageStats, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return UsageStats{}, err
	}
	total := stat.Blocks * uint64(stat.Bsize)
	free := stat.Bavail * uint64(stat.Bsize)
	var used uint64
	if total >= free {
		used = total - free
	}
	pct := 0.0
	if total > 0 {
		pct = float64(used) / float64(total) * 100.0
	}
	return UsageStats{
		TotalBytes:  total,
		UsedBytes:   used,
		FreeBytes:   free,
		UsedPercent: pct,
	}, nil
}
