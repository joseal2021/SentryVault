package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// SnapshotManager creates zero-downtime Copy-on-Write snapshots (`cp --reflink=always`)
// on XFS/Btrfs `/data` partitions so SentryVault can upload footage and serve the 4-camera
// Web Video Player while the Tesla continues recording uninterrupted on LUN 0.
type SnapshotManager struct {
	refreshMu    sync.Mutex   // serializes RefreshSnapshot / Release / CleanupStale
	rwMu         sync.RWMutex // protects active readers of the mounted snapshot
	snapDir      string
	mountPoint   string
	filesystem   string
	activeSnap   string
	activeMount  *LinuxMounter
	viewerDir    string // mounted snapshot dir (Linux) or mock media dir (Windows)
	reflinkReady *bool
}

func NewSnapshotManager(dataDir, mountPoint, filesystem string) *SnapshotManager {
	if mountPoint == "" {
		mountPoint = "/mnt/teslacam-snap"
	}
	return &SnapshotManager{
		snapDir:    filepath.Join(dataDir, "snapshots"),
		mountPoint: mountPoint,
		filesystem: filesystem,
	}
}

// SetMockViewerRoot allows the 4-camera Web Viewer to browse mock media on Windows.
func (s *SnapshotManager) SetMockViewerRoot(dir string) {
	s.rwMu.Lock()
	s.viewerDir = dir
	s.rwMu.Unlock()
}

// ViewerRoot returns the currently readable TeslaCam mount root for the Web Video Player.
func (s *SnapshotManager) ViewerRoot() string {
	s.rwMu.RLock()
	defer s.rwMu.RUnlock()
	return s.viewerDir
}

// Hold returns the currently readable snapshot root along with a release function that
// prevents RefreshSnapshot/Release from unmounting the snapshot while the caller reads it.
func (s *SnapshotManager) Hold() (string, func()) {
	s.rwMu.RLock()
	if s.viewerDir == "" {
		s.rwMu.RUnlock()
		return "", func() {}
	}
	return s.viewerDir, s.rwMu.RUnlock
}

// CleanupStale unmounts any leftover snapshot mount and removes orphaned snap-*.img
// files from previous sudden power-offs so XFS reflink blocks can be reclaimed.
func (s *SnapshotManager) CleanupStale(ctx context.Context) {
	if runtime.GOOS != "linux" {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.rwMu.Lock()
	defer s.rwMu.Unlock()

	s.releaseLocked(ctx)
	_ = NewLinuxMounter("", s.mountPoint, s.filesystem).Unmount(ctx)

	entries, err := os.ReadDir(s.snapDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "snap-") && !strings.HasPrefix(name, ".sv-reflink-") {
			continue
		}
		full := filepath.Join(s.snapDir, name)
		if strings.HasSuffix(name, ".img") {
			for _, dev := range findLoopDevicesForImage(ctx, full) {
				_ = exec.CommandContext(ctx, "losetup", "-d", dev).Run()
			}
		}
		_ = os.Remove(full)
	}
}

// SupportsReflink probes whether srcImage and snapDir sit on a CoW reflink filesystem (XFS/Btrfs).
func (s *SnapshotManager) SupportsReflink(ctx context.Context, srcImage string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	s.rwMu.RLock()
	if s.reflinkReady != nil {
		res := *s.reflinkReady
		s.rwMu.RUnlock()
		return res
	}
	s.rwMu.RUnlock()

	if err := os.MkdirAll(s.snapDir, 0o755); err != nil {
		return false
	}
	probeSrc := filepath.Join(filepath.Dir(srcImage), ".sv-reflink-src")
	probeDst := filepath.Join(s.snapDir, ".sv-reflink-dst")
	_ = os.WriteFile(probeSrc, []byte("probe"), 0o600)
	defer os.Remove(probeSrc)
	defer os.Remove(probeDst)

	ok := exec.CommandContext(ctx, "cp", "--reflink=always", probeSrc, probeDst).Run() == nil
	s.rwMu.Lock()
	s.reflinkReady = &ok
	s.rwMu.Unlock()
	return ok
}

// RefreshSnapshot creates a fresh instant CoW snapshot of srcImage WITHOUT detaching
// the USB gadget from Tesla, mounts it read-only, and cleans up the previous snapshot.
func (s *SnapshotManager) RefreshSnapshot(ctx context.Context, srcImage string) (string, error) {
	if runtime.GOOS != "linux" {
		return "", errors.New("reflink snapshots require Linux XFS/Btrfs")
	}

	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()

	// Wait briefly until Tesla finishes any active 60s write burst for a clean FAT state
	WaitForGadgetIdle(ctx, 25*time.Second)

	s.rwMu.Lock()
	defer s.rwMu.Unlock()

	if err := os.MkdirAll(s.snapDir, 0o755); err != nil {
		return "", err
	}

	// Release previous mounted snapshot cleanly before mounting the new one at mountPoint
	s.releaseLocked(ctx)

	now := time.Now().UTC()
	snapPath := filepath.Join(s.snapDir, fmt.Sprintf("snap-%s-%d.img", now.Format("20060102-150405"), now.Nanosecond()))
	out, err := exec.CommandContext(ctx, "cp", "--reflink=always", srcImage, snapPath).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("reflink snapshot failed: %w (%s)", err, string(out))
	}

	lm := NewLinuxMounter(snapPath, s.mountPoint, s.filesystem)
	mnt, err := lm.MountReadOnly(ctx)
	if err != nil {
		_ = os.Remove(snapPath)
		return "", fmt.Errorf("mount snapshot: %w", err)
	}

	s.activeSnap = snapPath
	s.activeMount = lm
	s.viewerDir = mnt
	return mnt, nil
}

// Release unmounts and deletes the active temporary CoW snapshot.
func (s *SnapshotManager) Release(ctx context.Context) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.rwMu.Lock()
	defer s.rwMu.Unlock()
	s.releaseLocked(ctx)
}

func (s *SnapshotManager) releaseLocked(ctx context.Context) {
	if s.activeMount != nil {
		_ = s.activeMount.Unmount(ctx)
		s.activeMount = nil
	}
	if s.activeSnap != "" {
		_ = os.Remove(s.activeSnap)
		s.activeSnap = ""
	}
	if runtime.GOOS == "linux" {
		s.viewerDir = ""
	}
}
