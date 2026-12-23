package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/leoleovich/3djuggler/gcodefeeder"
)

// Only the two original, stock E3D V6 MULTILANG files from Prusa v3.14.1.
// The SHA covers the entire two-section HEX including record separators.
const targetBuild = "3.14.1+8237_74a577bc0"

type mk3Image struct {
	digest string
	// avrdude verifies whole words, rounding an odd language size up by one.
	controller, languages int
}

func upgradeFor(p gcodefeeder.PrinterInfo) (mk3Image, bool) {
	if p.Firmware != "3.13.2" && p.Firmware != "3.13.3" {
		return mk3Image{}, false
	}
	switch p.Model {
	case "Prusa i3 MK3":
		return mk3Image{"94b59e331bad39a4a0b9d6336ab41832f7700252e5088bcaef65bdc9f62b37a2", 247400, 162470}, true
	case "Prusa i3 MK3S":
		return mk3Image{"c7d50410e5ba222c656829c77629d9cce106120af522913bcbc412ea8400de04", 248024, 166742}, true
	default:
		return mk3Image{}, false
	}
}

// PrusaSlicer's standalone build handles both the USB semicolon workaround
// and the second HEX section. Never resolve a programmer from PATH.
func programmerDigest() string {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/arm64":
		return "436f1e37490332c6ab7725dfeadf36a4b6a9f51c2563ed251b522838869c4fc2"
	case "linux/amd64":
		return "702b6ebca57e1a164dd7393e59672dec52c8a2b72131eb6f3b0fa756dee69476"
	default:
		return ""
	}
}

func readStaged(path string, limit int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errors.New("invalid staged file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) != st.Size() {
		return nil, errors.New("incomplete staged file")
	}
	return b, nil
}

// The upload directory can be on a noexec mount and can change between
// phases. Hash and use the same bytes, in an owner-only temporary directory.
func snapshot(dir, tmp, name, digest string, mode os.FileMode) error {
	b, err := readStaged(filepath.Join(dir, name), 2<<20)
	if err != nil {
		return err
	}
	if fmt.Sprintf("%x", sha256.Sum256(b)) != digest {
		return fmt.Errorf("wrong SHA-256 for %s", name)
	}
	return os.WriteFile(filepath.Join(tmp, name), b, mode)
}

// Check the current USB enumeration before every open. A reset of the AVR
// does not re-enumerate the separate Einsy USB-to-serial interface.
func usbIdentity(device string) (string, error) {
	if !strings.HasPrefix(device, "/dev/ttyACM") || filepath.Dir(device) != "/dev" {
		return "", errors.New("expected a direct ACM device")
	}
	iface, err := filepath.EvalSymlinks(filepath.Join("/sys/class/tty", filepath.Base(device), "device"))
	if err != nil {
		return "", err
	}
	root := filepath.Dir(iface)
	read := func(key string) string {
		b, err := os.ReadFile(filepath.Join(root, key))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	num := read("devnum")
	if read("idVendor") != "2c99" || read("idProduct") != "0002" || num == "" {
		return "", errors.New("expected an attached MK3 family printer")
	}
	return root + "/" + num, nil
}

func programSection(ctx context.Context, tmp, device string, section, size int) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	protocol := "wiring"
	if section == 1 {
		protocol = "arduino"
	}
	args := []string{"-v", "-p", "atmega2560", "-c", protocol, "-P", device, "-b", "115200", "-D"}
	if section == 1 {
		args = append(args, "-u") // Prusa's external flash has no AVR fuses.
	}
	args = append(args, "-U", fmt.Sprintf("flash:w:%d:prusa.hex:i", section))
	cmd := exec.CommandContext(ctx, filepath.Join(tmp, "avrdude-slic3r"), args...)
	cmd.Dir = tmp
	cmd.Env = []string{"LC_ALL=C"}
	var output bytes.Buffer
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("section %d: %w", section, err)
	}
	// Even a failed flash prints the normal goodbye. Require full readback.
	if !bytes.Contains(output.Bytes(), fmt.Appendf(nil, ": %d bytes of flash verified\n", size)) {
		return fmt.Errorf("section %d: missing readback verification", section)
	}
	return nil
}
