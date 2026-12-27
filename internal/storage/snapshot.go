package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// SnapshotManager creates zero-downtime Copy-on-Write snapshots (`cp --reflink=always`)
// on XFS/Btrfs `/data` partitions so SentryVault can upload footage and serve the 4-camera
// Web Video Player while the Tesla continues recording uninterrupted on LUN 0.
type SnapshotManager struct {
	mu           sync.Mutex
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
	s.mu.Lock()
	s.viewerDir = dir
	s.mu.Unlock()
}

// ViewerRoot returns the currently readable TeslaCam mount root for the Web Video Player.
func (s *SnapshotManager) ViewerRoot() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewerDir
}

// SupportsReflink probes whether srcImage and snapDir sit on a CoW reflink filesystem (XFS/Btrfs).
func (s *SnapshotManager) SupportsReflink(ctx context.Context, srcImage string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	s.mu.Lock()
	if s.reflinkReady != nil {
		res := *s.reflinkReady
		s.mu.Unlock()
		return res
	}
	s.mu.Unlock()

	if err := os.MkdirAll(s.snapDir, 0o755); err != nil {
		return false
	}
	probeSrc := filepath.Join(filepath.Dir(srcImage), ".sv-reflink-src")
	probeDst := filepath.Join(s.snapDir, ".sv-reflink-dst")
	_ = os.WriteFile(probeSrc, []byte("probe"), 0o600)
	defer os.Remove(probeSrc)
	defer os.Remove(probeDst)

	ok := exec.CommandContext(ctx, "cp", "--reflink=always", probeSrc, probeDst).Run() == nil
	s.mu.Lock()
	s.reflinkReady = &ok
	s.mu.Unlock()
	return ok
}

// RefreshSnapshot creates a fresh instant CoW snapshot of srcImage WITHOUT detaching
// the USB gadget from Tesla, runs `fsck -p` on the snapshot copy, mounts it read-only,
// and cleans up the previous snapshot.
func (s *SnapshotManager) RefreshSnapshot(ctx context.Context, srcImage string) (string, error) {
	if runtime.GOOS != "linux" {
		return "", errors.New("reflink snapshots require Linux XFS/Btrfs")
	}

	// Wait briefly until Tesla finishes any active 60s write burst for a clean FAT state
	WaitForGadgetIdle(ctx, 25*time.Second)

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.snapDir, 0o755); err != nil {
		return "", err
	}

	// Release previous mounted snapshot cleanly before mounting the new one at mountPoint
	s.releaseLocked(ctx)

	snapPath := filepath.Join(s.snapDir, fmt.Sprintf("snap-%s.img", time.Now().UTC().Format("20060102-150405")))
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
	s.mu.Lock()
	defer s.mu.Unlock()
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
