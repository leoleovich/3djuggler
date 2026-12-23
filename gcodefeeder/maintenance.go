package gcodefeeder

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

// MatchesBootFirmware compares an M115 release or build to an MK3 boot
// banner. Never discard a known build or treat a prerelease as a build number.
func MatchesBootFirmware(reported, banner string) bool {
	if reported == banner {
		return true
	}
	release, build, hasBuild := strings.Cut(reported, "+")
	suffix, ok := strings.CutPrefix(banner, release+"-")
	return ok && suffix != "" && suffix[0] >= '0' && suffix[0] <= '9' && (!hasBuild || suffix == build)
}

// CheckMK3 opens a dedicated maintenance session, never a print session.
// Opening USB resets the printer: the operator must first rule out an SD job.
func CheckMK3(device string, expected PrinterInfo) error {
	port, err := connect(device)
	if err != nil {
		return err
	}
	return checkMK3(port, expected)
}

func checkMK3(port probePort, expected PrinterInfo) error {
	_, err := probeAndCheck(port, func(live PrinterInfo, banner string, r *bufio.Reader) error {
		if banner != "" && !MatchesBootFirmware(expected.Firmware, banner) {
			return errors.New("unexpected boot firmware")
		}
		// A release-only reply is sufficient for an exact build only if this
		// connection also gave us that build in a complete boot banner.
		if release, _, hasBuild := strings.Cut(expected.Firmware, "+"); hasBuild && banner != "" && live.Firmware == release {
			live.Firmware = expected.Firmware
		}
		if live != expected {
			return errors.New("printer changed since identification")
		}
		// The name in M115 may come from EEPROM. Check the firmware's
		// compiled board/hotend variant and its runtime model including MMU.
		var revision, code string
		switch live.Model {
		case "Prusa i3 MK3":
			revision, code = "1_75mm_MK3-EINSy_10a-E3Dv6full", "300"
		case "Prusa i3 MK3S":
			revision, code = "1_75mm_MK3S-EINSy_10a-E3Dv6full", "302"
		default:
			return errors.New("not a stock MK3 or MK3S")
		}
		// Keep the original absolute read deadline. Never send the next
		// command until both the expected data and its own ok have arrived.
		for _, q := range []struct{ command, reply string }{
			{"M27", "Not SD printing"}, {"PRUSA Rev", revision}, {"M862.2 Q", code},
		} {
			if n, err := io.WriteString(port, q.command+"\n"); err != nil {
				return err
			} else if n != len(q.command)+1 {
				return io.ErrShortWrite
			}
			for _, want := range []string{q.reply, "ok"} {
				line, err := r.ReadSlice('\n')
				if err != nil {
					return fmt.Errorf("%s: %w", q.command, err)
				}
				if strings.TrimSpace(string(line)) != want {
					return fmt.Errorf("unexpected %s response", q.command)
				}
			}
		}
		return nil
	})
	return err
}
