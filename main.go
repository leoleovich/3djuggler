package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/leoleovich/3djuggler/juggler"
	log "github.com/sirupsen/logrus"
)

var (
	waitingForButtonInterval = 10 * time.Minute
	pollingInterval          = 5 * time.Second
	defaultListen            = "[::1]:8888"
	defaultSerial            = "/dev/ttyACM0"
)

// version reports the commit this binary was built from, which the Go
// toolchain records automatically. Nothing needs to be passed at build time.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	return versionFromSettings(info.Settings)
}

// versionFromSettings renders the build settings the toolchain recorded. It is
// separate from version so it can be tested: a test binary is a synthesised
// main package and does not reliably carry VCS metadata of its own.
func versionFromSettings(settings []debug.BuildSetting) string {
	var revision string
	var modified bool
	for _, setting := range settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}

	if revision == "" {
		return "unknown"
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if modified {
		revision += "-dirty"
	}
	return revision
}

type InternEndpoint struct {
	APIApp      string `json:"api_app"`
	APIKey      string `json:"api_key"`
	APIURI      string `json:"api_uri"`
	PrinterName string `json:"printerName"`
	OfficeName  string `json:"officeName"`
	job         *juggler.Job
}

// String redacts the API key so the config can be logged safely.
func (ie *InternEndpoint) String() string {
	return fmt.Sprintf(
		"&{APIApp:%s APIKey:[REDACTED] APIURI:%s PrinterName:%s OfficeName:%s}",
		ie.APIApp, ie.APIURI, ie.PrinterName, ie.OfficeName,
	)
}

type Config struct {
	Listen string
	Serial string
	// Insecure disables TLS certificate verification. Set by the -insecure
	// flag, not by the config file.
	Insecure bool `json:"-"`
	// preserve the typo for backward compatibility
	InternEndpoint *InternEndpoint `json:"InternEnpoint"`
}

// loadConfig reads and validates the daemon configuration.
func loadConfig(path string) (*Config, error) {
	byteValue, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("can't read main config: %w", err)
	}

	config := &Config{}
	if err := json.Unmarshal(byteValue, config); err != nil {
		return nil, fmt.Errorf("can't decode main config: %w", err)
	}

	if config.InternEndpoint == nil {
		return nil, fmt.Errorf("config %q is missing the InternEnpoint section", path)
	}
	if config.InternEndpoint.APIURI == "" {
		return nil, fmt.Errorf("config %q is missing api_uri", path)
	}
	// Every API call sends both credentials, so an empty one fails at
	// runtime on the first request rather than at startup.
	if config.InternEndpoint.APIApp == "" {
		return nil, fmt.Errorf("config %q is missing api_app", path)
	}
	if config.InternEndpoint.APIKey == "" {
		return nil, fmt.Errorf("config %q is missing api_key", path)
	}
	if config.InternEndpoint.PrinterName == "" {
		return nil, fmt.Errorf("config %q is missing printerName", path)
	}
	if config.InternEndpoint.OfficeName == "" {
		return nil, fmt.Errorf("config %q is missing officeName", path)
	}

	if config.Listen == "" {
		config.Listen = defaultListen
	}
	if config.Serial == "" {
		config.Serial = defaultSerial
	}

	return config, nil
}

func main() {
	var configFile, logFile string
	var verbose, insecure bool

	flag.StringVar(&configFile, "config", "3djuggler.json", "Main config")
	flag.StringVar(&logFile, "log", "/var/log/3djuggler.log", "Where to log")
	flag.BoolVar(&verbose, "verbose", false, "Use verbose log output")
	flag.BoolVar(&insecure, "insecure", false, "Skip TLS certificate verification (development only)")
	flag.Parse()

	if verbose {
		log.SetLevel(log.DebugLevel)
	} else {
		log.SetLevel(log.InfoLevel)
	}
	log.SetOutput(os.Stdout)

	file, err := os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		log.Fatalf("Failed to log to file %s: %v", logFile, err)
	}
	log.SetOutput(file)
	defer file.Close()

	config, err := loadConfig(configFile)
	if err != nil {
		log.Fatal(err)
	}
	config.Insecure = insecure
	log.Infof("config: %v", config.InternEndpoint)

	daemon := &Daemon{
		firmwareDir: filepath.Dir(configFile),
		config:      config,
		job:         &juggler.Job{Status: juggler.StatusWaitingJob},
		ie: &InternEndpoint{
			APIApp: config.InternEndpoint.APIApp,
			APIKey: config.InternEndpoint.APIKey,
			APIURI: config.InternEndpoint.APIURI,

			PrinterName: config.InternEndpoint.PrinterName,
			OfficeName:  config.InternEndpoint.OfficeName,
			job:         &juggler.Job{},
		},
	}

	daemon.Start()
}
