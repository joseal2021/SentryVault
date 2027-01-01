package wifi

import (
	"bufio"
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"sentryvault/internal/logging"
)

// StartFirmwareWatchdog monitors new kernel dmesg lines (`dmesg -W`) on Raspberry Pi Zero 2 W
// for the known Broadcom brcmfmac firmware hang ("failed to enable fw supplicant") and
// automatically reloads the Wi-Fi kernel modules (with cooldown) if two consecutive errors appear.
func StartFirmwareWatchdog(ctx context.Context, logger *logging.RingLogger) {
	if runtime.GOOS != "linux" {
		return
	}
	go func() {
		backoff := 5 * time.Second
		var lastReload time.Time
		const reloadCooldown = 2 * time.Minute

		sleepCtx := func(d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			// Use `dmesg -W` (--follow-new) so historical boot messages are never replayed into reload loops
			cmd := exec.CommandContext(ctx, "dmesg", "-W")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				if !sleepCtx(backoff) {
					return
				}
				if backoff < 60*time.Second {
					backoff *= 2
				}
				continue
			}
			if err := cmd.Start(); err != nil {
				if !sleepCtx(backoff) {
					return
				}
				if backoff < 60*time.Second {
					backoff *= 2
				}
				continue
			}

			backoff = 5 * time.Second
			scanner := bufio.NewScanner(stdout)
			scanner.Buffer(make([]byte, 0, 16*1024), 128*1024)
			failStreak := 0
			for scanner.Scan() {
				line := scanner.Text()
				if strings.Contains(line, "failed to enable fw supplicant") {
					failStreak++
					if failStreak >= 2 {
						failStreak = 0
						if !lastReload.IsZero() && time.Since(lastReload) < reloadCooldown {
							continue
						}
						lastReload = time.Now()
						if logger != nil {
							logger.Warn("wifi", "Detected brcmfmac firmware wedge — reloading Wi-Fi kernel driver")
						}
						_ = exec.CommandContext(ctx, "modprobe", "-r", "brcmfmac", "cfg80211", "brcmutil").Run()
						if !sleepCtx(1 * time.Second) {
							_ = cmd.Wait()
							return
						}
						_ = exec.CommandContext(ctx, "modprobe", "brcmfmac").Run()
					}
				} else {
					failStreak = 0
				}
			}
			_ = cmd.Wait()
			if !sleepCtx(backoff) {
				return
			}
			if backoff < 60*time.Second {
				backoff *= 2
			}
		}
	}()
}
