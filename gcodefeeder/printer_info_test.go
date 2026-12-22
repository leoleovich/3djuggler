package gcodefeeder

import (
	"bufio"
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.bug.st/serial"
)

func TestBootVersion(t *testing.T) {
	for _, tt := range []struct {
		name string
		boot []string
		want PrinterInfo
	}{
		{"before reset", []string{"echo: 3.13.3-7094", "echstart"}, PrinterInfo{Firmware: "3.13.3-7094"}},
		{"buffered after reset", []string{"MMU is Ofstart", "echo: 3.14.1-8237_74a577bc0", "MMU is Off", "ok"}, PrinterInfo{Firmware: "3.14.1-8237_74a577bc0"}},
		{"no banner", []string{"echo:start", "ok"}, PrinterInfo{}},
		{"Buddy", []string{"start", "FIRMWARE_NAME:Prusa-Firmware-Buddy 6.5.3-RC+12776 (Github) PROTOCOL_VERSION:1.0 MACHINE_TYPE:Prusa-MK4S EXTRUDER_COUNT:1"}, PrinterInfo{Model: "Prusa-MK4S", Firmware: "6.5.3-RC+12776"}},
		{"slicer requirement", []string{"start", "echo: M115 U3.14.1"}, PrinterInfo{}},
		{"truncated", []string{"start", "echo: 3.14."}, PrinterInfo{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := startReader(t, tt.boot...)
			if got := f.PrinterInfo(); got != tt.want {
				t.Errorf("PrinterInfo() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// A printer that never reports a version must see exactly the same commands,
// with each one waiting for its own ok no matter how long the printer is quiet.
func TestNoFirmwareProbeOrSkippedAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newFakePrinter([]string{"start", "ok", "ok"})
		p.autoOK = false
		f := NewFeederWithPort(p, strings.NewReader("G28\nG1 X1\nM115 U3.14.1\n"))
		defer f.Cancel()
		done := make(chan error, 1)
		go func() { done <- f.Feed() }()

		want := "\nM118 start\n"
		for _, cmd := range []string{"G28", "G1 X1", "M115 U3.14.1"} {
			want += cmd + "\n"
			time.Sleep(time.Minute) // virtual time
			synctest.Wait()
			if got := strings.Join(p.writtenLines(), ""); got != want {
				t.Fatalf("before acknowledging %q: sent %q, want %q", cmd, got, want)
			}
			p.emit("ok")
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(testTimeout):
			t.Fatal("feed did not finish after the final acknowledgement")
		}
		if got := f.PrinterInfo(); got != (PrinterInfo{}) {
			t.Errorf("invented printer information: %+v", got)
		}
	})
}

func TestIdentificationFromJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newFakePrinter([]string{"start"})
		p.autoOK = false
		f := NewFeederWithPort(p, strings.NewReader("M115\nG28\n"))
		defer f.Cancel()
		done := make(chan error, 1)
		go func() { done <- f.Feed() }()
		time.Sleep(time.Minute)
		p.emit("FIRMWARE_NAME:Prusa-Firmware 3.12.2 based on Marlin PROTOCOL_VERSION:1.0 MACHINE_TYPE:Prusa i3 MK3S EXTRUDER_COUNT:1")
		p.emit("Cap:PRUSA_MMU2:1")
		p.emit("echo: 9.9.9")
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := strings.Join(p.writtenLines(), ""); got != "\nM118 start\nM115\n" {
			t.Fatalf("sent %q before the job's M115 was acknowledged", got)
		}
		if got := f.PrinterInfo(); got != (PrinterInfo{Model: "Prusa i3 MK3S", Firmware: "3.12.2"}) || f.Status() != Printing {
			t.Fatalf("got %+v, status %v", got, f.Status())
		}
		p.emit("ok")
		synctest.Wait()
		p.emit("ok")
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(testTimeout):
			t.Fatal("feed did not finish after the final acknowledgement")
		}
	})
}

// bootPort splits the banner across bufio and the driver's receive queue.
type bootPort struct {
	*fakePrinter
	queued      string
	mode        time.Duration
	failRestore bool
}

func (p *bootPort) SetReadTimeout(d time.Duration) error {
	if d == serial.NoTimeout && p.failRestore {
		return errors.New("cannot restore blocking mode")
	}
	p.mode = d
	return nil
}

func (p *bootPort) Read(dst []byte) (int, error) {
	if p.mode != 0 {
		return p.fakePrinter.Read(dst)
	}
	n := copy(dst, p.queued[:min(3, len(p.queued))])
	p.queued = p.queued[n:]
	return n, nil
}

func TestDrainBootBanner(t *testing.T) {
	p := &bootPort{fakePrinter: newFakePrinter(nil), queued: "13.3-7094\r\nok\necho: 9.9.9", mode: serial.NoTimeout}
	f := NewFeederWithPort(p, strings.NewReader(""))
	f.reader = bufio.NewReader(strings.NewReader("ok\necho: 3."))
	if _, err := f.reader.Peek(1); err != nil {
		t.Fatal(err)
	}
	if err := f.drainInput(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.PrinterInfo().Firmware; got != "3.13.3-7094" {
		t.Errorf("firmware = %q", got)
	}
	if p.mode != serial.NoTimeout || f.reader.Buffered() != 0 || p.resets != 1 {
		t.Error("drain did not restore blocking reads and purge both buffers")
	}
}

func TestRestoreFailureStopsBeforeGcode(t *testing.T) {
	shortenTimings(t)
	p := &bootPort{fakePrinter: newFakePrinter([]string{"start"}), mode: serial.NoTimeout, failRestore: true}
	f := NewFeederWithPort(p, strings.NewReader("G28\n"))
	if err := f.Feed(); err == nil || f.Status() != Error {
		t.Fatalf("Feed() = %v, status %v", err, f.Status())
	}
	if strings.Contains(strings.Join(p.writtenLines(), ""), "G28") {
		t.Fatal("sent gcode after failing to restore blocking reads")
	}
}
