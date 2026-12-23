package gcodefeeder

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const mk3Report = "FIRMWARE_NAME:Prusa-Firmware 3.14.1 based on Marlin PROTOCOL_VERSION:1.0 MACHINE_TYPE:Prusa i3 MK3S EXTRUDER_COUNT:1\r\n"

type probeStub struct {
	writes strings.Builder
	boot   string
	delay  time.Duration
	reply  string
	limit  time.Duration
	busy   bool
	purges int
	closed bool
}

func (p *probeStub) ResetInputBuffer() error {
	p.purges++
	return nil
}

func (p *probeStub) SetReadTimeout(d time.Duration) error {
	p.limit = d
	return nil
}

func (p *probeStub) Close() error {
	p.closed = true
	return nil
}

func (p *probeStub) Write(b []byte) (int, error) {
	if p.purges != 2 || p.closed {
		return 0, errors.New("write outside the probe")
	}
	return p.writes.Write(b)
}

func (p *probeStub) Read(b []byte) (int, error) {
	if p.closed || p.limit <= 0 {
		return 0, io.ErrClosedPipe
	}
	if p.writes.Len() == 0 {
		if p.boot == "" {
			time.Sleep(p.limit)
			return 0, nil
		}
		b[0], p.boot = p.boot[0], p.boot[1:]
		return 1, nil
	}
	if p.delay > 0 {
		time.Sleep(min(p.delay, p.limit))
		if p.delay >= p.limit {
			return 0, nil
		}
		p.delay = 0
	}
	if p.reply != "" {
		// Split both the identification and the final ok across reads.
		n := copy(b, p.reply[:1])
		p.reply = p.reply[n:]
		return n, nil
	}
	if p.busy && p.limit > time.Second {
		time.Sleep(time.Second)
		return copy(b, "echo:busy: processing\n"), nil
	}
	time.Sleep(p.limit)
	return 0, nil
}

func TestProbeBootBanner(t *testing.T) {
	const boot = "start\r\necho: 3.14.1-8237_74a577bc0\r\necho:MMU is Off\n"
	for _, tt := range []struct {
		name, startup, reply string
		elapsed              time.Duration
		want                 PrinterInfo
	}{
		{"LCD clears", boot, mk3Report + "ok\n", 34 * time.Second, PrinterInfo{Model: "Prusa i3 MK3S", Firmware: "3.14.1"}},
		{"LCD stays busy", boot, "echo:busy: paused for user\n", 44 * time.Second, PrinterInfo{Firmware: "3.14.1-8237_74a577bc0"}},
		{"no final ok", boot, mk3Report, 44 * time.Second, PrinterInfo{}},
		{"no start", "echo: 3.13.3-7094\n" + mk3Report + "ok\n", "", 14 * time.Second, PrinterInfo{}},
		{"reset clears old banner", boot + "start\n", "", 14 * time.Second, PrinterInfo{}},
		{"truncated banner", "start\necho: 3.14.1-82", "", 14 * time.Second, PrinterInfo{}},
		{"slicer request", "start\nM115 U3.14.1\n", "", 14 * time.Second, PrinterInfo{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &probeStub{boot: tt.startup, reply: tt.reply, delay: 30 * time.Second}
				start := time.Now()
				got, err := probePrinter(p)
				if got != tt.want || (err == nil) != (tt.want.Model != "") || (err != nil && !errors.Is(err, context.DeadlineExceeded)) || time.Since(start) != tt.elapsed {
					t.Fatalf("got %+v, %v after %v, want %+v after %v", got, err, time.Since(start), tt.want, tt.elapsed)
				}
				if !p.closed || p.writes.String() != "M115\n" {
					t.Fatalf("closed=%t, wrote %q", p.closed, p.writes.String())
				}
			})
		})
	}
}

func TestProbePrinter(t *testing.T) {
	for _, tt := range []struct {
		name    string
		reply   string
		want    PrinterInfo
		busy    bool
		timeout bool
	}{
		{
			name: "MK3S", reply: mk3Report + "Cap:PRUSA_MMU2:1\nok\r\n",
			want: PrinterInfo{Model: "Prusa i3 MK3S", Firmware: "3.14.1"},
		},
		{
			name:  "Buddy",
			reply: "FIRMWARE_NAME:Prusa-Firmware-Buddy 6.5.3-RC+12776 (Github) PROTOCOL_VERSION:1.0 MACHINE_TYPE:Prusa-MK4S EXTRUDER_COUNT:1\nCap:AUTOREPORT_TEMP:1\nok\n",
			want:  PrinterInfo{Model: "Prusa-MK4S", Firmware: "6.5.3-RC+12776"},
		},
		{name: "silent", timeout: true},
		{name: "busy cannot extend deadline", reply: mk3Report, busy: true, timeout: true},
		{name: "partial ok", reply: mk3Report + "ok", timeout: true},
		{name: "glued ok", reply: mk3Report + "UUIok\n", timeout: true},
		{name: "banner alone", reply: "echo: 3.13.3-7094\nok\n"},
		{name: "stale ok", reply: "ok\n" + mk3Report},
		{name: "bad report", reply: "FIRMWARE_NAME:Unknown\nok\n"},
		{name: "reset", reply: mk3Report + "okstart\nok\n"},
		{name: "firmware error", reply: mk3Report + "Error: printer halted\nok\n"},
		{name: "conflicting reports", reply: mk3Report + mk3Report + "ok\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &probeStub{reply: tt.reply, busy: tt.busy}
				start := time.Now()
				got, err := probePrinter(p)
				if got != tt.want || (err == nil) != (tt.want.Model != "") {
					t.Fatalf("probe = %+v, %v, want %+v", got, err, tt.want)
				}
				if tt.timeout && (!errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 14*time.Second) {
					t.Fatalf("timeout = %v after %v", err, time.Since(start))
				}
				if !p.closed || p.writes.String() != "M115\n" {
					t.Fatalf("closed=%t, wrote %q", p.closed, p.writes.String())
				}
			})
		})
	}
}
