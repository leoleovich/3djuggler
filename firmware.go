package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/leoleovich/3djuggler/gcodefeeder"
	"github.com/leoleovich/3djuggler/juggler"
	log "github.com/sirupsen/logrus"
)

const recoveryFile = "prusa.hold"
const firmwareRecovery juggler.JobStatus = "Printer firmware recovery required"

// The nonce ties the administrator's request to this uninterrupted idle
// interval. It isn't a password: only the trusted file uploader can apply it.
type firmwareStatus struct {
	Nonce  string `json:"nonce,omitempty"`
	Result string `json:"result,omitempty"`
}

func (d *Daemon) firmwareHandler(w http.ResponseWriter, _ *http.Request) {
	d.mu.RLock()
	status, printer := d.firmware, d.printer
	d.mu.RUnlock()
	image, _ := upgradeFor(printer)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(struct {
		firmwareStatus
		Printer    string `json:"printer"`
		Model      string `json:"model"`
		Current    string `json:"current"`
		Target     string `json:"target"`
		Image      string `json:"image_sha256,omitempty"`
		Programmer string `json:"programmer_sha256,omitempty"`
	}{status, d.ie.PrinterName, printer.Model, printer.Firmware, targetBuild, image.digest, programmerDigest()}); err != nil {
		log.Warnf("Firmware status: %v", err)
	}
}

func (d *Daemon) invalidateFirmwareRequest() {
	d.mu.Lock()
	d.firmware.Nonce = ""
	d.mu.Unlock()
}

// Called only by the polling loop, after a successful empty queue response.
// The loop owns serial handoff: no HTTP handler can start an upgrade.
func (d *Daemon) checkFirmware(ctx context.Context) {
	d.mu.Lock()
	current := d.printer
	image, ok := upgradeFor(current)
	if !ok || programmerDigest() == "" || d.job.Status != juggler.StatusWaitingJob || d.job.ID != 0 || d.feeder != nil || len(d.statusChan) != 0 {
		d.firmware.Nonce = ""
		d.mu.Unlock()
		return
	}
	nonce := d.firmware.Nonce
	d.mu.Unlock()

	path := filepath.Join(d.firmwareDir, "prusa.apply")
	data, err := readStaged(path, 256)
	if errors.Is(err, os.ErrNotExist) {
		// Don't issue a new nonce while a stale request is stuck on disk.
		if nonce == "" {
			d.mu.Lock()
			d.firmware.Nonce = rand.Text()
			d.mu.Unlock()
		}
		return
	}
	d.invalidateFirmwareRequest()
	// Consume even a malformed request, but never flash if removal failed.
	if err = errors.Join(err, os.Remove(path)); err != nil {
		log.Warnf("Cannot consume prusa.apply: %v", err)
	}
	if err != nil || nonce == "" || !validRequest(string(data), d.ie.PrinterName, nonce, image.digest, time.Now()) {
		d.mu.Lock()
		d.firmware.Result = "request rejected"
		d.mu.Unlock()
		return
	}

	d.mu.Lock()
	d.job.Status = "Updating printer firmware"
	d.firmware.Result = "checking"
	d.mu.Unlock()
	installed, err := installFirmware(ctx, d.firmwareDir, d.config.Serial, current, image, programmerDigest(), mk3Hardware{usbIdentity, gcodefeeder.CheckMK3, programSection})
	if err != nil {
		log.Errorf("Firmware update failed: %v", err)
		if errors.Is(err, errFirmwareWrite) {
			d.requireRecovery()
			return
		}
		if d.recoveryRequired() {
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		d.printer = installed
		d.firmware.Result = "verified"
	} else {
		d.firmware.Result = "preflight failed"
	}
	d.job.Status = juggler.StatusWaitingJob
}

func validRequest(text, printer, nonce, digest string, now time.Time) bool {
	line, name, ok := strings.Cut(text, "\n")
	if !ok || name != printer+"\n" {
		return false
	}
	fields := strings.Fields(line)
	if len(fields) != 3 || fields[0] != nonce || fields[1] != digest {
		return false
	}
	expires, err := strconv.ParseInt(fields[2], 10, 64)
	return err == nil && expires > now.Unix() && expires <= now.Add(2*time.Minute).Unix()
}

// A power loss between flash sections must never retry the update or start
// printing. On restart, check the latch before even opening the serial port.
func (d *Daemon) recoveryRequired() bool {
	if _, err := os.Lstat(filepath.Join(d.firmwareDir, recoveryFile)); errors.Is(err, os.ErrNotExist) {
		return false
	}
	d.requireRecovery()
	return true
}

var errFirmwareWrite = errors.New("firmware write not confirmed")

func (d *Daemon) requireRecovery() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.job.Status = firmwareRecovery
	d.firmware = firmwareStatus{Result: "recovery required"}
	d.printer = gcodefeeder.PrinterInfo{}
}

func holdPrinter(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, recoveryFile), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	folder, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(folder.Sync(), folder.Close())
}

type mk3Hardware struct {
	identity func(string) (string, error)
	check    func(string, gcodefeeder.PrinterInfo) error
	program  func(context.Context, string, string, int, int) error
}

func installFirmware(ctx context.Context, dir, device string, current gcodefeeder.PrinterInfo, image mk3Image, programmer string, hw mk3Hardware) (gcodefeeder.PrinterInfo, error) {
	var empty gcodefeeder.PrinterInfo
	tmp, err := os.MkdirTemp("", "3djuggler-")
	if err != nil {
		return empty, err
	}
	defer os.RemoveAll(tmp)
	if err := snapshot(dir, tmp, "prusa.hex", image.digest, 0600); err != nil {
		return empty, err
	}
	if err := snapshot(dir, tmp, "avrdude-slic3r", programmer, 0700); err != nil {
		return empty, err
	}
	id, err := hw.identity(device)
	if err != nil {
		return empty, err
	}
	if err := hw.check(device, current); err != nil {
		return empty, fmt.Errorf("preflight: %w", err)
	}
	if err := holdPrinter(dir); err != nil {
		return empty, fmt.Errorf("saving recovery marker: %w", err)
	}
	// Even if the storage disappears, a partial write must keep this process
	// out of the queue. The on-disk hold independently covers restarts.
	updated := gcodefeeder.PrinterInfo{Model: current.Model, Firmware: targetBuild}
	if err := hw.flash(ctx, tmp, device, id, image, updated); err != nil {
		return empty, errors.Join(errFirmwareWrite, err)
	}
	if err := os.Remove(filepath.Join(dir, recoveryFile)); err != nil {
		return empty, errors.Join(errFirmwareWrite, err)
	}
	return updated, nil
}

func (hw mk3Hardware) flash(ctx context.Context, tmp, device, id string, image mk3Image, updated gcodefeeder.PrinterInfo) error {
	for section, size := range []int{image.controller, image.languages} {
		if live, err := hw.identity(device); err != nil || live != id {
			return errors.New("printer USB connection changed")
		}
		log.Infof("Programming Prusa section %d (%d bytes)", section, size)
		if err := hw.program(ctx, tmp, device, section, size); err != nil {
			return err
		}
	}
	if live, err := hw.identity(device); err != nil || live != id {
		return errors.New("printer USB connection changed after write")
	}
	if err := hw.check(device, updated); err != nil {
		return fmt.Errorf("post-flash check: %w", err)
	}
	return nil
}
