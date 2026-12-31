//go:build linux

package storage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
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

	if mounted, curRO := mountPointMode(m.mountPoint); mounted {
		if !readOnly && curRO {
			if err := m.unmountLocked(ctx); err != nil {
				return "", fmt.Errorf("cannot remount %s rw: %w", m.mountPoint, err)
			}
		} else {
			if m.loopDev == "" && m.imagePath != "" {
				if devs := findLoopDevicesForImage(ctx, m.imagePath); len(devs) > 0 {
					m.loopDev = devs[0]
				}
			}
			m.mounted = true
			return m.mountPoint, nil
		}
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
	targetDev := waitPartitionDevice(ctx, loopDev)

	// Auto-detect actual filesystem (Tesla may reformat to exfat or vfat in-car)
	fsType := probeFilesystem(ctx, targetDev, m.filesystem)

	// Best-effort auto-repair before mounting (works for both vfat & exfat with -p)
	if !readOnly {
		_ = exec.CommandContext(ctx, "fsck", targetDev, "--", "-p").Run()
	}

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
	return m.unmountLocked(ctx)
}

func (m *LinuxMounter) unmountLocked(ctx context.Context) error {
	if isMountPointActive(m.mountPoint) {
		_ = exec.CommandContext(ctx, "sync").Run()
		// Retry normal umount with short backoff. NEVER fall back to lazy unmount (-l)
		// because attaching USB while the kernel holds a rw mount corrupts FAT32/exFAT.
		backoffs := []time.Duration{0, 400 * time.Millisecond, 1000 * time.Millisecond}
		var lastErr error
		var lastOut string
		unmounted := false
		for _, delay := range backoffs {
			if delay > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(delay):
				}
			}
			out, err := exec.CommandContext(ctx, "umount", m.mountPoint).CombinedOutput()
			if err == nil || !isMountPointActive(m.mountPoint) {
				unmounted = true
				break
			}
			lastErr = err
			lastOut = strings.TrimSpace(string(out))
		}
		if !unmounted {
			return fmt.Errorf("umount %s failed (refusing lazy unmount): %w (%s)", m.mountPoint, lastErr, lastOut)
		}
	}

	seen := make(map[string]bool)
	var devs []string
	if m.loopDev != "" {
		seen[m.loopDev] = true
		devs = append(devs, m.loopDev)
	}
	if m.imagePath != "" {
		for _, d := range findLoopDevicesForImage(ctx, m.imagePath) {
			if !seen[d] {
				seen[d] = true
				devs = append(devs, d)
			}
		}
	}
	for _, d := range devs {
		_ = exec.CommandContext(ctx, "losetup", "-d", d).Run()
	}
	if m.imagePath != "" {
		if remaining := findLoopDevicesForImage(ctx, m.imagePath); len(remaining) > 0 {
			return fmt.Errorf("loop device(s) still attached for %s: %v", m.imagePath, remaining)
		}
	}

	m.loopDev = ""
	m.mounted = false
	return nil
}

func (m *LinuxMounter) DiskUsage(path string) (UsageStats, error) {
	if path == "" {
		path = m.mountPoint
	}
	return GetDiskUsage(path)
}

func waitPartitionDevice(ctx context.Context, loopDev string) string {
	_ = exec.CommandContext(ctx, "udevadm", "settle", "--timeout=5").Run()
	partDev := loopDev + "p1"
	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		if _, err := os.Stat(partDev); err == nil {
			return partDev
		}
		if time.Now().After(deadline) {
			return loopDev
		}
		select {
		case <-ctx.Done():
			return loopDev
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func findLoopDevicesForImage(ctx context.Context, imagePath string) []string {
	out, err := exec.CommandContext(ctx, "losetup", "-j", imagePath).Output()
	if err != nil {
		return nil
	}
	var devs []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if idx := strings.Index(line, ":"); idx > 0 {
			dev := strings.TrimSpace(line[:idx])
			if strings.HasPrefix(dev, "/dev/loop") {
				devs = append(devs, dev)
			}
		}
	}
	return devs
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
	mounted, _ := mountPointMode(target)
	return mounted
}

func mountPointMode(target string) (bool, bool) {
	clean := filepath.Clean(target)
	raw, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && filepath.Clean(fields[1]) == clean {
			ro := false
			for _, opt := range strings.Split(fields[3], ",") {
				if opt == "ro" {
					ro = true
					break
				}
			}
			return true, ro
		}
	}
	return false, false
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
