package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/leoleovich/3djuggler/gcodefeeder"
	"github.com/leoleovich/3djuggler/juggler"
	log "github.com/sirupsen/logrus"
)

// statusChangeTimeout bounds how long a handler waits for the polling loop to
// pick up a requested status change before giving up.
var statusChangeTimeout = 30 * time.Second

// statusPollInterval is how often a handler re-checks for the status change.
var statusPollInterval = 100 * time.Millisecond

type Daemon struct {
	config     *Config
	ie         *InternEndpoint
	statusChan chan juggler.JobStatus

	firmwareDir string

	// mu guards job, feeder, firmware and printer, which are read by HTTP handlers while
	// the polling loop writes them.
	firmware firmwareStatus
	mu       sync.RWMutex
	job      *juggler.Job
	feeder   *gcodefeeder.Feeder
	// Cache the last report so /info can show it while the port is closed.
	printer gcodefeeder.PrinterInfo
}

// jobSnapshot returns a copy of the current job, safe to read outside the lock.
func (daemon *Daemon) jobSnapshot() juggler.Job {
	daemon.mu.RLock()
	defer daemon.mu.RUnlock()
	return *daemon.job
}

func (daemon *Daemon) jobStatus() juggler.JobStatus {
	daemon.mu.RLock()
	defer daemon.mu.RUnlock()
	return daemon.job.Status
}

func (daemon *Daemon) currentFeeder() *gcodefeeder.Feeder {
	daemon.mu.RLock()
	defer daemon.mu.RUnlock()
	return daemon.feeder
}

func (daemon *Daemon) setFeeder(f *gcodefeeder.Feeder) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	daemon.feeder = f
}

func (daemon *Daemon) printerInfo() gcodefeeder.PrinterInfo {
	daemon.mu.RLock()
	defer daemon.mu.RUnlock()
	return daemon.printer
}

// Keep each report as a unit. A firmware-only banner doesn't identify a model.
func (daemon *Daemon) rememberPrinter(info gcodefeeder.PrinterInfo) {
	if info == (gcodefeeder.PrinterInfo{}) {
		return
	}
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	if info.Model == "" && daemon.printer.Model != "" && gcodefeeder.MatchesBootFirmware(daemon.printer.Firmware, info.Firmware) {
		return
	}
	daemon.printer = info
}

// mutateJob applies fn to the job under the write lock.
func (daemon *Daemon) mutateJob(fn func(*juggler.Job)) {
	daemon.mu.Lock()
	defer daemon.mu.Unlock()
	fn(daemon.job)
}

func (daemon *Daemon) registerHandlers(mux *http.ServeMux) {
	mux.HandleFunc("/info", daemon.InfoHandler)
	mux.HandleFunc("GET /firmware", daemon.firmwareHandler)
	mux.HandleFunc("/start", daemon.StartHandler)
	mux.HandleFunc("/pause", daemon.PauseHandler)
	mux.HandleFunc("/reschedule", daemon.RescheduleHandler)
	mux.HandleFunc("/cancel", daemon.CancelHandler)
	mux.HandleFunc("/version", daemon.VersionHandler)
}

func (daemon *Daemon) Start() {
	if daemon.config.Insecure {
		log.Warning("TLS certificate verification is DISABLED (-insecure)")
		http.DefaultTransport.(*http.Transport).TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // #nosec G402 -- opt-in via -insecure flag
	}

	mux := http.NewServeMux()
	daemon.registerHandlers(mux)
	server := &http.Server{
		Addr:              daemon.config.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	// Bind first so a second daemon cannot reset the printer on its way out.
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		log.Fatal(err)
	}
	daemon.statusChan = make(chan juggler.JobStatus, 10)
	log.Debug("Started http server on ", daemon.config.Listen)
	go daemon.poll()
	log.Fatal(server.Serve(listener))
}

func (daemon *Daemon) poll() {
	// Keep the status API up, but never open USB or poll for a job after
	// an interrupted flash. Recovery requires an operator and a restart.
	if daemon.recoveryRequired() {
		log.Error("Printer firmware recovery required")
		return
	}
	var err error

	// Finish the USB query before the queue can hand us a job.
	info, probeErr := gcodefeeder.ProbePrinter(daemon.config.Serial)
	if probeErr != nil {
		log.Warnf("Startup printer check failed: %v", probeErr)
	}
	// Even when M115 times out, the MK3 may have announced its firmware.
	daemon.rememberPrinter(info)

	var oldStatus juggler.JobStatus

	if err := daemon.ie.reschedule(); err != nil {
		log.Error("reschedule failed: ", err)
	}
	for range time.Tick(pollingInterval) {
		select {
		case status := <-daemon.statusChan:
			daemon.mutateJob(func(j *juggler.Job) { j.Status = status })
			log.Debugf("Assigning status '%s'", status)
			job := daemon.jobSnapshot()
			if err := daemon.ie.reportJobStatusChange(&job); err != nil {
				log.Error("Can't report it to intern: ", err)
			}
		default:
			log.Debug("No status updates")
		}
		log.Infof("My status is: '%s'", daemon.jobStatus())

		heartbeatErr := daemon.ie.reportStat()
		if heartbeatErr != nil {
			log.Error(heartbeatErr)
		}

		switch daemon.jobStatus() {
		case juggler.StatusWaitingJob, juggler.StatusButtonTimeout:
			daemon.mutateJob(func(j *juggler.Job) { j.ID = 0 })
			err = daemon.ie.nextJob()
			if errors.Is(err, ErrNothingToPrint) && heartbeatErr == nil {
				log.Debug("Nothing to print")
				if daemon.jobStatus() == juggler.StatusButtonTimeout && daemon.currentFeeder() == nil && len(daemon.statusChan) == 0 {
					daemon.mutateJob(func(j *juggler.Job) { j.Status = juggler.StatusWaitingJob })
				}
				daemon.checkFirmware(context.Background())
				if daemon.jobStatus() == firmwareRecovery {
					return
				}
				break
			}
			daemon.invalidateFirmwareRequest()
			if err != nil {
				if !errors.Is(err, ErrNothingToPrint) {
					log.Error(err)
				}
				break
			}
			daemon.mutateJob(func(j *juggler.Job) {
				j.ID = daemon.ie.job.ID
				j.Filename = daemon.ie.job.Filename
				j.FileContent = daemon.ie.job.FileContent
				j.Progress = daemon.ie.job.Progress
				j.Owner = daemon.ie.job.Owner
				j.Color = daemon.ie.job.Color
				j.Fetched = time.Now()
				j.Scheduled = time.Now().Add(waitingForButtonInterval)
			})

			daemon.UpdateStatus(juggler.StatusWaitingButton)
			fallthrough

		case juggler.StatusWaitingButton:
			job := daemon.jobSnapshot()
			log.Info("Job ", job.ID, " is waiting")
			err = daemon.ie.getJob(job.ID)
			if err != nil {
				log.Error("Can't get job status from intern: ", err)
			} else {
				log.Info("Job status on intern: ", daemon.ie.job.Status)
			}
			if err == nil && daemon.ie.job.Status == juggler.StatusCancelling {
				log.Info("The job is cancelling")
				daemon.UpdateStatus(juggler.StatusCancelling)
				break
			}

			if job.Scheduled.After(time.Now()) {
				log.Info("Waiting ", int(time.Until(job.Scheduled).Seconds()), " more seconds for somebody to press the button")
			} else {
				log.Warning("Nobody pressed the button on time")
				log.Warning("Timeout while waiting for a job. Switching back to ", job.Status)
				daemon.UpdateStatus(juggler.StatusButtonTimeout)
			}

		case juggler.StatusSending:
			if oldStatus != juggler.StatusWaitingButton && oldStatus != juggler.StatusPaused {
				log.Warningf("Forbidden status change sequence, from %s to %s. Ignoring", oldStatus, daemon.jobStatus())
				continue
			}

			job := daemon.jobSnapshot()
			log.Info("Sending to printer")
			log.Debug("FileSize: ", len(job.FileContent))

			feeder, ferr := gcodefeeder.NewFeeder(
				daemon.config.Serial,
				strings.NewReader(job.FileContent),
			)
			if ferr != nil {
				log.Error("Failed to create Feeder: ", ferr)
				// Without a feeder the job can never print. Tell intern
				// instead of silently retrying forever.
				daemon.UpdateStatus(juggler.StatusCancelling)
				break
			}
			daemon.setFeeder(feeder)
			daemon.UpdateStatus(juggler.StatusPrinting)

			go func() {
				if err := feeder.Feed(); err != nil {
					log.Error(err)
				}
			}()

		case juggler.StatusPrinting:
			job := daemon.jobSnapshot()
			log.Infof("Job %d is currently printing", job.ID)
			// Check status from intern
			err = daemon.ie.getJob(job.ID)
			if err != nil {
				log.Error("Can't report status to intern: ", err)
			}
			if err == nil && daemon.ie.job.Status == juggler.StatusCancelling {
				log.Info("Cancelling the job")
				daemon.UpdateStatus(juggler.StatusCancelling)
				break
			}
			feeder := daemon.currentFeeder()
			if feeder == nil {
				log.Error("Printing without a feeder, cancelling")
				daemon.UpdateStatus(juggler.StatusCancelling)
				break
			}
			daemon.rememberPrinter(feeder.PrinterInfo())
			feederStatus := feeder.Status()
			progress := float64(feeder.Progress())
			daemon.mutateJob(func(j *juggler.Job) {
				j.Progress = progress
				j.FeederStatus = feederStatus
			})

			switch feederStatus {
			case gcodefeeder.Printing:
				// We need to update percentage of print
				snapshot := daemon.jobSnapshot()
				if err := daemon.ie.reportJobStatusChange(&snapshot); err != nil {
					log.Error("Can't report it to intern: ", err)
				}
			case gcodefeeder.Finished:
				daemon.UpdateStatus(juggler.StatusFinished)
			case gcodefeeder.Error:
				daemon.UpdateStatus(juggler.StatusCancelling)
			case gcodefeeder.ManuallyPaused, gcodefeeder.FSensorBusy, gcodefeeder.MMUBusy:
				daemon.UpdateStatus(juggler.StatusPaused)
			default:
				log.Warning("Printing. Feeder status is: ", feederStatus)
			}
		case juggler.StatusPaused:
			job := daemon.jobSnapshot()
			if daemon.pollPausedJob() {
				break
			}
			feeder := daemon.currentFeeder()
			if feeder == nil {
				log.Error("Paused without a feeder, cancelling")
				daemon.UpdateStatus(juggler.StatusCancelling)
				break
			}
			feederStatus := feeder.Status()
			daemon.mutateJob(func(j *juggler.Job) { j.FeederStatus = feederStatus })
			log.Infof("Job %d is currently paused", job.ID)
			switch feederStatus {
			case gcodefeeder.Printing:
				daemon.UpdateStatus(juggler.StatusPrinting)
			case gcodefeeder.Error:
				daemon.UpdateStatus(juggler.StatusCancelling)
			default:
				log.Warning("Paused. Feeder status is: ", feederStatus)
			}
		case juggler.StatusCancelling, juggler.StatusFinished:
			daemon.finishJob()
		default:
			log.Error("Job ", daemon.jobSnapshot(), " is in a weird state")
		}

		oldStatus = daemon.jobStatus()
	}
}

// pollPausedJob reports whether the job was cancelled on intern while paused.
//
// A pause never times out, so this is the only state a job can sit in
// indefinitely. Intern signals a cancel by setting the row to Cancelling and
// waiting for the daemon to reap it, so a branch that never reads the row back
// can never see one.
func (daemon *Daemon) pollPausedJob() bool {
	if err := daemon.ie.getJob(daemon.jobSnapshot().ID); err != nil {
		log.Error("Can't get job status from intern: ", err)
		return false
	}
	if daemon.ie.job.Status != juggler.StatusCancelling {
		return false
	}
	log.Info("Cancelling the job")
	daemon.UpdateStatus(juggler.StatusCancelling)
	return true
}

func (daemon *Daemon) UpdateStatus(status juggler.JobStatus) {
	select {
	case daemon.statusChan <- status:
		log.Debugf("Requesting status change to: '%s'", status)
	default:
		log.Error("Unable to request status change. statusChan is full")
	}
}

// finishJob runs the terminal state: stop the feeder, delete the job from
// intern, and only then allow the daemon to look for more work. It is a
// method so the "do not advance on a failed delete" rule can be tested
// without driving the whole polling loop.
func (daemon *Daemon) finishJob() {
	if feeder := daemon.currentFeeder(); feeder != nil && feeder.Status() != gcodefeeder.Finished {
		log.Info("Stopping feeder")
		feeder.Cancel()
	}

	log.Info("Deleting from intern")
	job := daemon.jobSnapshot()
	if err := daemon.ie.deleteJob(&job); err != nil {
		// Do not advance. The backend may still hold this job, and fetching
		// again from WaitingJob would print it a second time. Stay in the
		// terminal state and retry on the next tick.
		log.Errorf("Failed to delete job %d, will retry: %v", job.ID, err)
		return
	}
	daemon.setFeeder(nil)
	daemon.UpdateStatus(juggler.StatusWaitingJob)
}

// awaitStatus blocks until the polling loop has applied the expected status,
// or the timeout expires. Returns false on timeout.
func (daemon *Daemon) awaitStatus(expected juggler.JobStatus) bool {
	deadline := time.Now().Add(statusChangeTimeout)
	for time.Now().Before(deadline) {
		if daemon.jobStatus() == expected {
			return true
		}
		log.Infof("Waiting for %s status to be set", expected)
		time.Sleep(statusPollInterval)
	}
	log.Errorf("Timed out waiting for status %s", expected)
	return false
}

// InfoHandler gives provides with json containing job status and some other important fields
func (daemon *Daemon) InfoHandler(w http.ResponseWriter, _ *http.Request) {
	log.Infof("Received info handler request")
	// Add headers to allow AJAX
	juggler.SetJSONHeaders(w)

	current := daemon.jobSnapshot()
	printer := daemon.printerInfo()
	job := &juggler.Job{
		ID:              current.ID,
		Owner:           current.Owner,
		Filename:        current.Filename,
		Progress:        current.Progress,
		Status:          current.Status,
		Color:           current.Color,
		Fetched:         current.Fetched,
		Scheduled:       current.Scheduled,
		PrinterName:     daemon.config.InternEndpoint.PrinterName,
		PrinterModel:    printer.Model,
		PrinterFirmware: printer.Firmware,
	}

	b, err := json.Marshal(job)
	if err != nil {
		log.Errorf("Failed to respond on /info request: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, string(b))
}

// StartHandler acknowledged start of the job
func (daemon *Daemon) StartHandler(w http.ResponseWriter, _ *http.Request) {
	log.Infof("Received start handler request")
	// Add headers to allow AJAX
	juggler.SetHeaders(w)

	switch daemon.jobStatus() {
	case juggler.StatusWaitingButton:
		// Initial start
		daemon.UpdateStatus(juggler.StatusSending)
		if !daemon.awaitStatus(juggler.StatusSending) {
			http.Error(w, "timed out waiting for job to start", http.StatusServiceUnavailable)
		}
		return
	case juggler.StatusPaused:
		// Unpause
		feeder := daemon.currentFeeder()
		if feeder == nil {
			http.Error(w, "no active print to resume", http.StatusConflict)
			return
		}
		feeder.Start()
		daemon.UpdateStatus(juggler.StatusPrinting)
		if !daemon.awaitStatus(juggler.StatusPrinting) {
			http.Error(w, "timed out waiting for job to resume", http.StatusServiceUnavailable)
		}
		return
	}

	errS := fmt.Sprintf("Ignore buttonpress in '%v' status", daemon.jobStatus())
	log.Info(errS)
	http.Error(w, errS, http.StatusBadRequest)
}

// RescheduleHandler resets the time when the job will start
func (daemon *Daemon) RescheduleHandler(w http.ResponseWriter, _ *http.Request) {
	log.Infof("Received reschedule handler request")
	// Add headers to allow AJAX
	juggler.SetHeaders(w)

	if daemon.jobStatus() != juggler.StatusWaitingButton {
		errS := fmt.Sprintf("Ignore reschedule in '%v' status", daemon.jobStatus())
		log.Info(errS)
		http.Error(w, errS, http.StatusBadRequest)
		return
	}

	daemon.mutateJob(func(j *juggler.Job) {
		j.Fetched = time.Now()
		j.Scheduled = time.Now().Add(waitingForButtonInterval)
	})
}

// CancelHandler cancels job execution
func (daemon *Daemon) CancelHandler(w http.ResponseWriter, _ *http.Request) {
	log.Infof("Received cancel handler request")
	// Add headers to allow AJAX
	juggler.SetHeaders(w)

	if daemon.jobSnapshot().ID == 0 {
		errS := "Ignore cancel, no job scheduled"
		log.Info(errS)
		http.Error(w, errS, http.StatusBadRequest)
		return
	}

	daemon.mutateJob(func(j *juggler.Job) { j.Scheduled = time.Time{} })
	daemon.UpdateStatus(juggler.StatusCancelling)
	// The loop moves from Cancelling to WaitingJob on its own, so either
	// state means the cancel was accepted.
	if !daemon.awaitStatusAny(juggler.StatusCancelling, juggler.StatusWaitingJob) {
		http.Error(w, "timed out waiting for job to cancel", http.StatusServiceUnavailable)
	}
}

// awaitStatusAny blocks until the job reaches any of the expected statuses.
func (daemon *Daemon) awaitStatusAny(expected ...juggler.JobStatus) bool {
	deadline := time.Now().Add(statusChangeTimeout)
	for time.Now().Before(deadline) {
		current := daemon.jobStatus()
		for _, e := range expected {
			if current == e {
				return true
			}
		}
		log.Infof("Waiting for one of %v status to be set", expected)
		time.Sleep(statusPollInterval)
	}
	log.Errorf("Timed out waiting for any of statuses %v", expected)
	return false
}

// PauseHandler pauses job execution
func (daemon *Daemon) PauseHandler(w http.ResponseWriter, _ *http.Request) {
	log.Infof("Received pause handler request")
	// Add headers to allow AJAX
	juggler.SetHeaders(w)

	if daemon.jobStatus() != juggler.StatusPrinting {
		errS := "Ignore pause, not printing"
		log.Info(errS)
		http.Error(w, errS, http.StatusBadRequest)
		return
	}

	feeder := daemon.currentFeeder()
	if feeder == nil {
		http.Error(w, "no active print to pause", http.StatusConflict)
		return
	}
	feeder.Pause()
	daemon.UpdateStatus(juggler.StatusPaused)
	if !daemon.awaitStatus(juggler.StatusPaused) {
		http.Error(w, "timed out waiting for job to pause", http.StatusServiceUnavailable)
	}
}

// VersionHandler reports the commit this daemon was built from
func (daemon *Daemon) VersionHandler(w http.ResponseWriter, _ *http.Request) {
	log.Infof("Received version handler request")
	// Add headers to allow AJAX
	juggler.SetHeaders(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, version())
}
