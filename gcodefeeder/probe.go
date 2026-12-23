package gcodefeeder

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

func parseIdentification(line string) (PrinterInfo, bool) {
	m := printerInfoRegexp.FindStringSubmatch(line)
	if m == nil || strings.TrimSpace(m[2]) == "" {
		return PrinterInfo{}, false
	}
	return PrinterInfo{Model: strings.TrimSpace(m[2]), Firmware: m[1]}, true
}

// ProbePrinter asks for the model and firmware once, then releases the port.
// On a timeout it can return a firmware-only MK3 boot banner with the error.
// Do not use Feed here. Its cleanup sends heater and fan commands.
func ProbePrinter(deviceName string) (PrinterInfo, error) {
	port, err := connect(deviceName)
	if err != nil {
		return PrinterInfo{}, fmt.Errorf("opening printer: %w", err)
	}
	return probePrinter(port)
}

type probePort interface {
	io.ReadWriteCloser
	ResetInputBuffer() error
	SetReadTimeout(time.Duration) error
}

func probePrinter(port probePort) (PrinterInfo, error) {
	return probeAndCheck(port, nil)
}

func probeAndCheck(port probePort, check func(PrinterInfo, string, *bufio.Reader) error) (info PrinterInfo, err error) {
	defer func() {
		if closeErr := port.Close(); closeErr != nil {
			info = PrinterInfo{}
			err = errors.Join(err, fmt.Errorf("closing printer: %w", closeErr))
		}
	}()

	// The MK3 prints its firmware before it can answer commands. Keep that
	// banner separate from the reply: even an old M115 and ok are discarded.
	banner, err := readBootFirmware(port)
	if err != nil {
		return PrinterInfo{}, fmt.Errorf("reading startup input: %w", err)
	}
	if err := port.ResetInputBuffer(); err != nil {
		return PrinterInfo{}, fmt.Errorf("clearing startup input: %w", err)
	}
	const query = "M115\n"
	if n, err := io.WriteString(port, query); err != nil {
		return PrinterInfo{}, fmt.Errorf("writing M115: %w", err)
	} else if n != len(query) {
		return PrinterInfo{}, io.ErrShortWrite
	}

	// A boot-time LCD prompt can hold the MK3 for 30 seconds. Give it
	// time to finish without ever resending M115 or extending the deadline.
	wait := 10 * time.Second
	if banner != "" {
		wait = 40 * time.Second
	}
	r := bufio.NewReader(probeReader{port, time.Now().Add(wait)})
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && info.Model == "" {
				return PrinterInfo{Firmware: banner}, fmt.Errorf("reading M115: %w", err)
			}
			return PrinterInfo{}, fmt.Errorf("reading M115: %w", err)
		}
		text := strings.TrimSpace(string(line))
		switch {
		case text == "ok":
			if info.Model == "" {
				return PrinterInfo{}, errors.New("M115 acknowledged without identification")
			}
			if check != nil {
				if err := check(info, banner, r); err != nil {
					return PrinterInfo{}, err
				}
			}
			return info, nil
		case strings.HasPrefix(text, "FIRMWARE_NAME:"):
			report, valid := parseIdentification(text)
			if !valid || info.Model != "" {
				return PrinterInfo{}, errors.New("invalid or duplicate M115 identification")
			}
			info = report
		case strings.HasSuffix(text, "start"), strings.HasPrefix(text, "Error:"):
			return PrinterInfo{}, errors.New("printer reset or error during M115")
		}
	}
}

// Use the existing bootloader wait to collect complete lines. Buddy can be
// silent for the whole interval. Only a fresh start followed by the version
// echo counts, never a slicer command or an unacknowledged machine report.
func readBootFirmware(port probePort) (string, error) {
	if err := port.ResetInputBuffer(); err != nil {
		return "", err
	}
	deadline := time.Now().Add(4 * time.Second)
	r := bufio.NewReader(probeReader{port, deadline})
	started := false
	var firmware string
	for {
		line, err := r.ReadSlice('\n')
		if errors.Is(err, context.DeadlineExceeded) {
			// Some serial drivers round a timeout down to whole milliseconds.
			time.Sleep(time.Until(deadline))
			return firmware, nil
		}
		if err != nil {
			return "", err
		}
		text := strings.TrimSpace(string(line))
		if text == "start" {
			started, firmware = true, ""
		} else if started {
			if m := bootVersion.FindStringSubmatch(text); m != nil {
				firmware = m[1]
				started = false
			}
		}
	}
}

// The deadline covers the entire reply, including partial lines and a
// continuous stream of busy messages. Serial reads return (0, nil) on timeout.
type probeReader struct {
	port     probePort
	deadline time.Time
}

func (r probeReader) Read(buf []byte) (int, error) {
	remaining := time.Until(r.deadline)
	if remaining <= 0 {
		return 0, context.DeadlineExceeded
	}
	if err := r.port.SetReadTimeout(remaining); err != nil {
		return 0, err
	}
	n, err := r.port.Read(buf)
	if err == nil && (n == 0 || !time.Now().Before(r.deadline)) {
		return 0, context.DeadlineExceeded
	}
	return n, err
}
