package gcodefeeder

import (
	"strings"
	"testing"
	"testing/synctest"
)

func TestMaintenanceBuild(t *testing.T) {
	const target = "3.14.1+8237_74a577bc0"
	const correct = "start\necho: 3.14.1-8237_74a577bc0\n"
	for _, tt := range []struct {
		boot, report string
		want         bool
	}{
		{correct, "3.14.1", true}, {"", target, true},
		{"", "3.14.1", false}, {"start\necho: 3.14.1-8238\n", target, false},
		{correct, "3.14.1+8238", false},
	} {
		synctest.Test(t, func(t *testing.T) {
			p := &probeStub{boot: tt.boot, reply: strings.Replace(mk3Report, "3.14.1", tt.report, 1) + "ok\nNot SD printing\nok\n1_75mm_MK3S-EINSy_10a-E3Dv6full\nok\n302\nok\n"}
			err := checkMK3(p, PrinterInfo{Model: "Prusa i3 MK3S", Firmware: target})
			if (err == nil) != tt.want {
				t.Fatalf("%+v: %v", tt, err)
			}
		})
	}
}

func TestCheckMK3(t *testing.T) {
	const commands = "M115\nM27\nPRUSA Rev\nM862.2 Q\n"
	const idle = "Not SD printing\r\nok\n"
	const rev = "1_75mm_MK3S-EINSy_10a-E3Dv6full\nok\n"
	const ready = idle + rev + "302\nok\n"
	const report = mk3Report + "ok\n"
	for _, tt := range []struct {
		name, model, reply, sent string
		success                  bool
	}{
		{"stock MK3S", "Prusa i3 MK3S", report + ready, commands, true},
		{"stock MK3", "Prusa i3 MK3", strings.ReplaceAll(strings.ReplaceAll(report+ready, "MK3S", "MK3"), "302\n", "300\n"), commands, true},
		{"different model", "Prusa i3 MK3", report + ready, "M115\n", false},
		{"missing ack", "Prusa i3 MK3S", mk3Report, "M115\n", false},
		{"SD paused", "Prusa i3 MK3S", report + "SD print paused\nok\n", "M115\nM27\n", false},
		{"SD job", "Prusa i3 MK3S", report + "SD printing byte 11/750\nok\n", "M115\nM27\n", false},
		{"Revo with stock name", "Prusa i3 MK3S", report + strings.Replace(ready, "E3Dv6full", "E3DREVO", 1), "M115\nM27\nPRUSA Rev\n", false},
		{"revision not acknowledged", "Prusa i3 MK3S", report + idle + strings.TrimSuffix(rev, "ok\n"), "M115\nM27\nPRUSA Rev\n", false},
		{"MMU", "Prusa i3 MK3S", report + idle + rev + "30302\nok\n", commands, false},
		{"reset", "Prusa i3 MK3S", report + idle + rev + "302\nstart\n", commands, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &probeStub{reply: tt.reply}
				err := checkMK3(p, PrinterInfo{Model: tt.model, Firmware: "3.14.1"})
				if (err == nil) != tt.success || p.writes.String() != tt.sent || !p.closed {
					t.Fatalf("check: %v, sent %q, closed=%v", err, p.writes.String(), p.closed)
				}
			})
		})
	}
}
