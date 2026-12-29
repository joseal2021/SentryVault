package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"sentryvault/internal/config"
	"sentryvault/internal/uploader"
)

func (s *Syncer) syncRcloneMirror(ctx context.Context, cfg config.Config, src config.MediaSource, mediaRoot string) (SyncResult, error) {
	if src.RcloneMirror == nil {
		return SyncResult{}, errors.New("missing rclone_mirror config")
	}

	var dest *config.Destination
	for i := range cfg.Destinations {
		if cfg.Destinations[i].ID == src.RcloneMirror.DestinationID {
			dest = &cfg.Destinations[i]
			break
		}
	}
	if dest == nil {
		return SyncResult{}, fmt.Errorf("referenced destination %q not found", src.RcloneMirror.DestinationID)
	}

	localTarget := targetSubdir(mediaRoot, src.TargetFolder, "Music")
	if err := os.MkdirAll(localTarget, 0o755); err != nil {
		return SyncResult{}, err
	}

	// Build temporary isolated rclone.conf using the existing uploader logic
	rc := uploader.NewRcloneUploader()
	confText, err := rc.BuildRcloneConfig(ctx, cfg, *dest)
	if err != nil {
		return SyncResult{}, err
	}
	confPath := filepath.Join(cfg.Device.DataDir, "config", "rclone_media.conf")
	if err := config.AtomicWriteFile(confPath, []byte(confText), 0o600); err != nil {
		return SyncResult{}, err
	}

	// Build remote path: if RemoteSubpath is set, resolve relative to destination root
	remoteSrc := uploader.RemoteRoot(*dest)
	sub := strings.Trim(strings.ReplaceAll(src.RcloneMirror.RemoteSubpath, "\\", "/"), "/")
	if sub != "" {
		if strings.HasSuffix(remoteSrc, ":") {
			remoteSrc += sub
		} else {
			remoteSrc += "/" + sub
		}
	}

	rcloneAction := "copy"
	if src.RcloneMirror.DeleteExtraneous {
		rcloneAction = "sync"
	}

	binary := cfg.Sync.RcloneBinary
	if binary == "" {
		binary = "rclone"
	}
	transfers := cfg.Sync.RcloneTransfers
	if transfers <= 0 {
		transfers = 2
	}

	args := []string{
		rcloneAction,
		remoteSrc,
		localTarget,
		"--config", confPath,
		"--transfers", strconv.Itoa(transfers),
		"--modify-window", "2s", // FAT32 2-second mtime granularity prevents unnecessary re-copies
		"--retries", "3",
		"--include", "*.mp3",
		"--include", "*.m4a",
		"--include", "*.m4b",
		"--include", "*.flac",
		"--include", "*.ogg",
		"--include", "*.wav",
		"--include", "*.opus",
		"--include", "*.aac",
		"--include", "*.fseq",
		"--include", "*.jpg",
		"--include", "*.jpeg",
		"--include", "*.png",
	}
	if strings.TrimSpace(cfg.Sync.BandwidthLimit) != "" {
		args = append(args, "--bwlimit", strings.TrimSpace(cfg.Sync.BandwidthLimit))
	}

	beforeCount := countFiles(localTarget)
	out, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
	if err != nil {
		return SyncResult{}, fmt.Errorf("rclone %s failed: %w (%s)", rcloneAction, err, strings.TrimSpace(string(out)))
	}
	afterCount := countFiles(localTarget)
	added := afterCount - beforeCount
	if added < 0 {
		added = 0
	}
	return SyncResult{FilesAdded: added}, nil
}

func countFiles(dir string) int {
	n := 0
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			n++
		}
		return nil
	})
	return n
}
