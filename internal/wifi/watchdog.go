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

// StartFirmwareWatchdog monitors kernel dmesg on Raspberry Pi Zero 2 W for the known
// Broadcom brcmfmac firmware hang ("failed to enable fw supplicant") and automatically
// reloads the Wi-Fi kernel modules if two consecutive errors appear.
func StartFirmwareWatchdog(ctx context.Context, logger *logging.RingLogger) {
	if runtime.GOOS != "linux" {
		return
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			cmd := exec.CommandContext(ctx, "dmesg", "-w")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				time.Sleep(15 * time.Second)
				continue
			}
			if err := cmd.Start(); err != nil {
				time.Sleep(15 * time.Second)
				continue
			}

			scanner := bufio.NewScanner(stdout)
			failStreak := 0
			for scanner.Scan() {
				line := scanner.Text()
				if strings.Contains(line, "failed to enable fw supplicant") {
					failStreak++
					if failStreak >= 2 {
						if logger != nil {
							logger.Warn("wifi", "Detected brcmfmac firmware wedge — reloading Wi-Fi kernel driver")
						}
						_ = exec.CommandContext(ctx, "modprobe", "-r", "brcmfmac", "cfg80211", "brcmutil").Run()
						time.Sleep(1 * time.Second)
						_ = exec.CommandContext(ctx, "modprobe", "brcmfmac").Run()
						failStreak = 0
					}
				} else {
					failStreak = 0
				}
			}
			_ = cmd.Wait()
			time.Sleep(5 * time.Second)
		}
	}()
}
