package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/leoleovich/3djuggler/gcodefeeder"
	"github.com/leoleovich/3djuggler/juggler"
)

func TestUpgradeFor(t *testing.T) {
	for _, tt := range []struct {
		model, version string
		size           int
	}{
		{"Prusa i3 MK3", "3.13.2", 247400}, {"Prusa i3 MK3S", "3.13.3", 248024},
		{"Prusa i3 MK3-R", "3.13.3", 0}, {"Prusa i3 MK3S+R", "3.13.3", 0},
		{"Prusa-MK4", "6.1.3+7898", 0}, {"", "3.13.2-7080", 0},
		{"Prusa i3 MK3S", targetBuild, 0}, {"Prusa i3 MK3S", "3.15.0", 0},
		{"Prusa i3 MK3S", "3.13.3-RC", 0}, {"Prusa i3 MK3S", "", 0},
	} {
		image, ok := upgradeFor(gcodefeeder.PrinterInfo{Model: tt.model, Firmware: tt.version})
		if ok != (tt.size > 0) || image.controller != tt.size || (ok && len(image.digest) != 64) {
			t.Errorf("%+v: %+v, %v", tt, image, ok)
		}
	}
}

func putFile(t *testing.T, dir, name, data string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

func TestFirmwareRequest(t *testing.T) {
	if programmerDigest() == "" {
		t.Skip("no programmer for this platform")
	}
	d := newTestDaemon(juggler.StatusWaitingJob)
	d.firmwareDir = t.TempDir()
	d.printer = gcodefeeder.PrinterInfo{Model: "Prusa i3 MK3S", Firmware: "3.13.3"}
	image, _ := upgradeFor(d.printer)
	d.checkFirmware(t.Context())
	status := doRequest(d, "/firmware")
	var body map[string]string
	if err := json.Unmarshal(status.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	nonce := body["nonce"]
	if nonce == "" || body["printer"] != "North" || body["image_sha256"] != image.digest || body["target"] != targetBuild {
		t.Fatal(body)
	}
	mux := http.NewServeMux()
	d.registerHandlers(mux)
	for _, method := range []string{"PUT", "POST", "DELETE"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, "/firmware", strings.NewReader(nonce)))
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s returned %d", method, w.Code)
		}
	}
	now := time.Now()
	request := fmt.Sprintf("%s %s %d\nNorth\n", nonce, image.digest, now.Unix()+90)
	if !validRequest(request, "North", nonce, image.digest, now) ||
		validRequest(request, "South", nonce, image.digest, now) ||
		validRequest(request, "North", nonce, image.digest, now.Add(90*time.Second)) ||
		validRequest(request, "North", nonce, image.digest, now.Add(-time.Minute)) ||
		validRequest(request, "North", nonce, "wrong", now) ||
		validRequest(request+"extra", "North", nonce, image.digest, now) {
		t.Fatal("bad request validation")
	}
	putFile(t, d.firmwareDir, "prusa.apply", request)
	d.job.ID = 7
	d.checkFirmware(t.Context())
	if d.firmware.Nonce != "" || d.firmware.Result != "" {
		t.Fatalf("claimed while holding a job: %+v", d.firmware)
	}
	d.job.ID = 0
	d.checkFirmware(t.Context())
	d.checkFirmware(t.Context())
	if d.firmware.Result != "request rejected" {
		t.Fatal("replayed a previous idle interval", d.firmware)
	}
	d.checkFirmware(t.Context())
	putFile(t, d.firmwareDir, "prusa.apply", strings.Replace(request, nonce, d.firmware.Nonce, 1))
	putFile(t, d.firmwareDir, "prusa.hex", "untrusted")
	d.checkFirmware(t.Context())
	if d.firmware.Result != "preflight failed" || d.job.Status != juggler.StatusWaitingJob || d.recoveryRequired() {
		t.Fatal("bad image reached programmer")
	}
	if _, err := os.Stat(filepath.Join(d.firmwareDir, "prusa.apply")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("request not consumed")
	}
	for _, state := range []juggler.JobStatus{juggler.StatusWaitingButton, juggler.StatusPaused, juggler.StatusPrinting, juggler.StatusButtonTimeout, juggler.StatusCancelling, juggler.StatusSending, juggler.StatusFinished, firmwareRecovery} {
		d.job.Status = state
		d.checkFirmware(t.Context())
		if d.firmware.Nonce != "" {
			t.Fatalf("armed when %s", state)
		}
	}
	d.job.Status = juggler.StatusWaitingJob
	d.statusChan <- juggler.StatusSending
	d.checkFirmware(t.Context())
	if d.firmware.Nonce != "" {
		t.Fatal("armed with pending state change")
	}
	<-d.statusChan
	d.feeder = &gcodefeeder.Feeder{}
	d.checkFirmware(t.Context())
	if d.firmware.Nonce != "" {
		t.Fatal("armed with feeder")
	}
}

func TestMalformedFirmwareRequest(t *testing.T) {
	if programmerDigest() == "" {
		t.Skip("no programmer for this platform")
	}
	d := newTestDaemon(juggler.StatusWaitingJob)
	d.firmwareDir = t.TempDir()
	d.printer = gcodefeeder.PrinterInfo{Model: "Prusa i3 MK3S", Firmware: "3.13.3"}
	path := filepath.Join(d.firmwareDir, "prusa.apply")
	d.checkFirmware(t.Context())
	old := d.firmware.Nonce
	putFile(t, d.firmwareDir, "prusa.apply", strings.Repeat("x", 257))
	d.checkFirmware(t.Context())
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversized request not consumed: %v", err)
	}
	if old == "" || d.firmware.Nonce != "" || d.firmware.Result != "request rejected" {
		t.Fatalf("oversized request not rejected: %+v", d.firmware)
	}
	d.checkFirmware(t.Context())
	fresh := d.firmware.Nonce
	d.checkFirmware(t.Context())
	if fresh == "" || fresh == old || d.firmware.Nonce != fresh {
		t.Fatal("next idle nonce did not stay valid")
	}

	// A nonempty directory cannot be consumed. Never remove its contents or
	// advertise another nonce until an operator clears the obstruction.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	putFile(t, path, "keep", "untouched")
	for range 2 {
		d.checkFirmware(t.Context())
		if d.firmware.Nonce != "" || d.job.Status != juggler.StatusWaitingJob || d.recoveryRequired() {
			t.Fatalf("armed with blocked request: %+v", d.firmware)
		}
	}
	if data, err := os.ReadFile(filepath.Join(path, "keep")); err != nil || string(data) != "untouched" {
		t.Fatal("removed unrelated data", err)
	}
}

func TestFirmwareTransaction(t *testing.T) {
	for _, tt := range []struct {
		fail     string
		sections []int
		hold     bool
	}{
		{"success", []int{0, 1}, false}, {"wrong helper", nil, false}, {"preflight", nil, false},
		{"controller", []int{0}, true}, {"USB replaced", []int{0}, true}, {"languages", []int{0, 1}, true}, {"postflight", []int{0, 1}, true},
	} {
		t.Run(tt.fail, func(t *testing.T) {
			dir := t.TempDir()
			previous := gcodefeeder.PrinterInfo{Model: "Prusa i3 MK3S", Firmware: "3.13.3"}
			image := mk3Image{putFile(t, dir, "prusa.hex", "both sections"), 10, 12}
			tool := putFile(t, dir, "avrdude-slic3r", "helper")
			if tt.fail == "wrong helper" {
				putFile(t, dir, "avrdude-slic3r", "changed")
			}
			var sections []int
			checks := 0
			hw := mk3Hardware{
				identity: func(string) (string, error) {
					if tt.fail == "USB replaced" && len(sections) > 0 {
						return "other", nil
					}
					return "one", nil
				},
				check: func(_ string, want gcodefeeder.PrinterInfo) error {
					checks++
					if checks == 1 && want != previous || checks == 2 && (want.Model != previous.Model || want.Firmware != targetBuild) {
						t.Fatal(want)
					}
					if tt.fail == "preflight" || (checks == 2 && tt.fail == "postflight") {
						return errors.New("no match")
					}
					return nil
				},
				program: func(_ context.Context, tmp, _ string, section, size int) error {
					if _, err := os.Stat(filepath.Join(dir, recoveryFile)); err != nil {
						t.Fatal("write before latch", err)
					}
					sections = append(sections, section)
					if size != []int{10, 12}[section] {
						t.Fatal(size)
					}
					putFile(t, dir, "prusa.hex", "swapped during flash")
					if b, err := os.ReadFile(filepath.Join(tmp, "prusa.hex")); err != nil || string(b) != "both sections" {
						t.Fatal("programmed mutable upload")
					}
					if tt.fail == []string{"controller", "languages"}[section] {
						return errors.New("readback failed")
					}
					return nil
				},
			}
			got, err := installFirmware(t.Context(), dir, "fake", previous, image, tool, hw)
			if (err == nil) != (tt.fail == "success") || !slices.Equal(sections, tt.sections) {
				t.Fatalf("got %+v, %v, sections %v", got, err, sections)
			}
			if errors.Is(err, errFirmwareWrite) != tt.hold {
				t.Fatalf("lost in-memory recovery latch: %v", err)
			}
			if err == nil && (checks != 2 || got.Firmware != targetBuild) {
				t.Fatal("missing post-check")
			}
			d := newTestDaemon(juggler.StatusWaitingJob)
			d.firmwareDir = dir
			if d.recoveryRequired() != tt.hold {
				t.Fatalf("wrong restart behavior after %v", err)
			}
			if tt.hold {
				d.poll() // must return before touching USB or the backend
				if d.jobStatus() != firmwareRecovery || doRequest(d, "/start").Code != 400 {
					t.Fatal("accepted a job on recovery")
				}
			}
		})
	}
}

func TestProgrammerRequiresFullReadback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux helper")
	}
	for _, tt := range []struct {
		section, count, exit int
		success              bool
	}{{0, 100, 0, true}, {1, 100, 0, true}, {0, 100, 1, false}, {1, 0, 0, false}, {1, 16, 0, false}} {
		dir := t.TempDir()
		proto, extra := "wiring", ""
		if tt.section == 1 {
			proto, extra = "arduino", " -u"
		}
		script := fmt.Sprintf(`#!/bin/sh
[ "$*" = "-v -p atmega2560 -c %s -P fake -b 115200 -D%s -U flash:w:%d:prusa.hex:i" ] || exit 2
echo 'avrdude-slic3r: %d bytes of flash verified' >&2
exit %d
`, proto, extra, tt.section, tt.count, tt.exit)
		if err := os.WriteFile(filepath.Join(dir, "avrdude-slic3r"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if err := programSection(t.Context(), dir, "fake", tt.section, 100); (err == nil) != tt.success {
			t.Errorf("%+v: %v", tt, err)
		}
	}
}
