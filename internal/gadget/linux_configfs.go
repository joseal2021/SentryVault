package gadget

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	configFSRoot = "/sys/kernel/config/usb_gadget"
	udcClassDir  = "/sys/class/udc"
)

// ConfigFSController exposes one or two disk images via Linux libcomposite ConfigFS USB Mass Storage:
//   - lun.0: teslacam.img (read-write) for Tesla Dashcam & Sentry Mode
//   - lun.1: music.img (read-only, optional) for Tesla USB Music, Audiobooks & Podcasts
type ConfigFSController struct {
	mu             sync.Mutex
	name           string
	camImagePath   string
	mediaImagePath string
	attached       bool
}

func NewConfigFSController(name, camImagePath, mediaImagePath string) *ConfigFSController {
	if name == "" {
		name = "sentryvault"
	}
	return &ConfigFSController{
		name:           name,
		camImagePath:   camImagePath,
		mediaImagePath: mediaImagePath,
	}
}

func (c *ConfigFSController) Name() string {
	return c.name
}

func (c *ConfigFSController) gadgetDir() string {
	return filepath.Join(configFSRoot, c.name)
}

func (c *ConfigFSController) hasMediaImage() bool {
	if strings.TrimSpace(c.mediaImagePath) == "" {
		return false
	}
	info, err := os.Stat(c.mediaImagePath)
	return err == nil && !info.IsDir()
}

func (c *ConfigFSController) IsAttached() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	udcPath := filepath.Join(c.gadgetDir(), "UDC")
	raw, err := os.ReadFile(udcPath)
	if err != nil {
		return c.attached
	}
	return strings.TrimSpace(string(raw)) != ""
}

func (c *ConfigFSController) Attach(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, err := os.Stat(c.camImagePath); err != nil {
		return fmt.Errorf("backing image %s missing: %w", c.camImagePath, err)
	}

	_ = exec.CommandContext(ctx, "modprobe", "libcomposite").Run()
	udcName, err := findFirstUDC()
	if err != nil {
		return err
	}

	mediaActive := c.hasMediaImage()
	gdir := c.gadgetDir()
	udcPath := filepath.Join(gdir, "UDC")
	lun0File := filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "file")
	lun1File := filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "file")

	// Check if ConfigFS gadget is already bound (e.g. daemon restart / OTA update)
	// before rewriting attributes to avoid -EBUSY.
	if rawUDC, err := os.ReadFile(udcPath); err == nil {
		curUDC := strings.TrimSpace(string(rawUDC))
		if curUDC != "" {
			curLun0, _ := os.ReadFile(lun0File)
			lun0OK := strings.TrimSpace(string(curLun0)) == c.camImagePath
			lun1OK := false
			if mediaActive {
				curLun1, err1 := os.ReadFile(lun1File)
				lun1OK = err1 == nil && strings.TrimSpace(string(curLun1)) == c.mediaImagePath
			} else {
				curLun1, err1 := os.ReadFile(lun1File)
				lun1OK = errors.Is(err1, os.ErrNotExist) || strings.TrimSpace(string(curLun1)) == ""
			}
			if curUDC == udcName && lun0OK && lun1OK {
				c.attached = true
				return nil
			}
			// Bound with stale/mismatched config: cleanly detach before reconfiguring.
			if err := c.detachLocked(ctx); err != nil {
				return fmt.Errorf("detach stale gadget before attach: %w", err)
			}
		}
	}

	if err := c.ensureConfigFS(ctx, mediaActive); err != nil {
		return err
	}

	// Bind LUN 0 (TeslaCam read-write)
	if err := writeSysfs(lun0File, c.camImagePath); err != nil {
		return fmt.Errorf("set lun.0 file: %w", err)
	}

	// Bind LUN 1 (Tesla Media read-only) if music.img exists
	if mediaActive {
		if err := writeSysfs(lun1File, c.mediaImagePath); err != nil {
			return fmt.Errorf("set lun.1 file: %w", err)
		}
	}

	if err := writeSysfs(udcPath, udcName); err != nil {
		return fmt.Errorf("bind UDC %s: %w", udcName, err)
	}
	c.attached = true
	return nil
}

func (c *ConfigFSController) Detach(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.detachLocked(ctx)
}

func (c *ConfigFSController) detachLocked(ctx context.Context) error {
	gdir := c.gadgetDir()
	udcPath := filepath.Join(gdir, "UDC")
	if _, err := os.Stat(udcPath); errors.Is(err, os.ErrNotExist) {
		c.attached = false
		return nil
	}

	current, err := os.ReadFile(udcPath)
	if err == nil && strings.TrimSpace(string(current)) != "" {
		if err := writeSysfs(udcPath, ""); err != nil {
			return fmt.Errorf("unbind UDC: %w", err)
		}
	}

	// Clear both LUN backing file references and tear down ConfigFS completely so Tesla
	// sees a clean physical USB unplug + re-plug with zero stale FAT directory cache.
	_ = writeSysfs(filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "file"), "")
	lun1File := filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "file")
	if _, err := os.Stat(lun1File); err == nil {
		_ = writeSysfs(lun1File, "")
	}

	_ = os.Remove(filepath.Join(gdir, "configs", "c.1", "strings", "0x409"))
	_ = os.Remove(filepath.Join(gdir, "configs", "c.1", "mass_storage.0"))
	_ = os.Remove(filepath.Join(gdir, "functions", "mass_storage.0", "lun.1"))
	_ = os.Remove(filepath.Join(gdir, "functions", "mass_storage.0"))
	_ = os.Remove(filepath.Join(gdir, "configs", "c.1"))
	_ = os.Remove(filepath.Join(gdir, "strings", "0x409"))
	_ = os.Remove(gdir)

	// Mark detached immediately after unbinding UDC and tearing down ConfigFS
	c.attached = false

	// Flush host/kernel caches before returning
	_ = exec.CommandContext(ctx, "sync").Run()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(1500 * time.Millisecond):
	}

	return nil
}

func (c *ConfigFSController) ensureConfigFS(ctx context.Context, withMediaLUN bool) error {
	_ = exec.CommandContext(ctx, "modprobe", "libcomposite").Run()

	gdir := c.gadgetDir()
	dirs := []string{
		gdir,
		filepath.Join(gdir, "strings", "0x409"),
		filepath.Join(gdir, "configs", "c.1"),
		filepath.Join(gdir, "configs", "c.1", "strings", "0x409"),
		filepath.Join(gdir, "functions", "mass_storage.0"),
	}
	if withMediaLUN {
		dirs = append(dirs, filepath.Join(gdir, "functions", "mass_storage.0", "lun.1"))
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", d, err)
		}
	}

	serial := readPiSerial()
	camInquiry := formatInquiry("SentryVault CAM", c.camImagePath)
	type sysfsAttr struct {
		path string
		val  string
	}
	attrs := []sysfsAttr{
		// Device descriptors
		{filepath.Join(gdir, "idVendor"), "0x1d6b"},
		{filepath.Join(gdir, "idProduct"), "0x0104"},
		{filepath.Join(gdir, "bcdDevice"), "0x0100"},
		{filepath.Join(gdir, "bcdUSB"), "0x0200"},
		// Device strings
		{filepath.Join(gdir, "strings", "0x409", "serialnumber"), "SV-" + serial},
		{filepath.Join(gdir, "strings", "0x409", "manufacturer"), "SentryVault"},
		{filepath.Join(gdir, "strings", "0x409", "product"), "SentryVault TeslaCam & Media"},
		// Config descriptors & strings
		{filepath.Join(gdir, "configs", "c.1", "MaxPower"), "500"},
		{filepath.Join(gdir, "configs", "c.1", "strings", "0x409", "configuration"), "Dual-LUN Mass Storage"},
		// Function attributes
		{filepath.Join(gdir, "functions", "mass_storage.0", "stall"), "0"},
		// LUN 0 (TeslaCam read-write) in strict deterministic order
		{filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "cdrom"), "0"},
		{filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "ro"), "0"},
		{filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "removable"), "1"},
		{filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "nofua"), "0"},
		{filepath.Join(gdir, "functions", "mass_storage.0", "lun.0", "inquiry_string"), camInquiry},
	}
	if withMediaLUN {
		mediaInquiry := formatInquiry("SentryVault MEDIA", c.mediaImagePath)
		attrs = append(attrs,
			sysfsAttr{filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "cdrom"), "0"},
			sysfsAttr{filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "ro"), "1"},
			sysfsAttr{filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "removable"), "1"},
			sysfsAttr{filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "nofua"), "0"},
			sysfsAttr{filepath.Join(gdir, "functions", "mass_storage.0", "lun.1", "inquiry_string"), mediaInquiry},
		)
	}

	for _, a := range attrs {
		if err := writeSysfs(a.path, a.val); err != nil {
			return fmt.Errorf("write %s: %w", a.path, err)
		}
	}

	linkSrc := filepath.Join(gdir, "functions", "mass_storage.0")
	linkDst := filepath.Join(gdir, "configs", "c.1", "mass_storage.0")
	if _, err := os.Lstat(linkDst); errors.Is(err, os.ErrNotExist) {
		if err := os.Symlink(linkSrc, linkDst); err != nil {
			return fmt.Errorf("symlink mass_storage function: %w", err)
		}
	}

	return nil
}

func findFirstUDC() (string, error) {
	entries, err := os.ReadDir(udcClassDir)
	if err != nil {
		return "", fmt.Errorf("read %s (is dtoverlay=dwc2 enabled?): %w", udcClassDir, err)
	}
	for _, e := range entries {
		if strings.TrimSpace(e.Name()) != "" {
			return e.Name(), nil
		}
	}
	return "", errors.New("no USB device controller found in /sys/class/udc (check dtoverlay=dwc2)")
}

func readPiSerial() string {
	raw, err := os.ReadFile("/proc/device-tree/serial-number")
	if err == nil {
		s := strings.TrimSpace(strings.TrimRight(string(raw), "\x00"))
		if s != "" {
			return s
		}
	}
	return "SV0000000001"
}

func formatInquiry(prefix, imgPath string) string {
	info, err := os.Stat(imgPath)
	if err != nil {
		return prefix
	}
	gb := float64(info.Size()) / (1024 * 1024 * 1024)
	s := fmt.Sprintf("%s %.0fG", prefix, gb)
	if len(s) > 28 {
		s = s[:28]
	}
	return s
}

func writeSysfs(path, value string) error {
	return os.WriteFile(path, []byte(value+"\n"), 0o644)
}
