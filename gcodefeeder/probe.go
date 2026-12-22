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

func probePrinter(port probePort) (info PrinterInfo, err error) {
	defer func() {
		if closeErr := port.Close(); closeErr != nil {
			info = PrinterInfo{}
			err = errors.Join(err, fmt.Errorf("closing printer: %w", closeErr))
		}
	}()

	// Allow the MK3 bootloader to exit. Buddy may not send a boot banner at
	// all. Neither a banner nor an old ok is an answer to this query.
	time.Sleep(4 * time.Second)
	if err := port.ResetInputBuffer(); err != nil {
		return PrinterInfo{}, fmt.Errorf("clearing startup input: %w", err)
	}
	const query = "M115\n"
	if n, err := io.WriteString(port, query); err != nil {
		return PrinterInfo{}, fmt.Errorf("writing M115: %w", err)
	} else if n != len(query) {
		return PrinterInfo{}, io.ErrShortWrite
	}

	r := bufio.NewReader(probeReader{port, time.Now().Add(10 * time.Second)})
	for {
		line, err := r.ReadSlice('\n')
		if err != nil {
			return PrinterInfo{}, fmt.Errorf("reading M115: %w", err)
		}
		text := strings.TrimSpace(string(line))
		switch {
		case text == "ok":
			if info.Model == "" {
				return PrinterInfo{}, errors.New("M115 acknowledged without identification")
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
