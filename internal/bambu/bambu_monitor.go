package bambu

import (
	"3dp-controller/internal/printer"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Compile-time assertion that *Monitor satisfies printer.Printer.
var _ printer.Printer = (*Monitor)(nil)

// staleThreshold is how long without a fresh report before the printer is
// considered disconnected (covers half-open TCP that paho hasn't noticed).
const staleThreshold = 30 * time.Second

// evaluateInterval matches the moonraker monitor's state cadence.
const evaluateInterval = 2 * time.Second

// printErrorPausedByUser (HMS 0300-8001, "Printing was paused by the user") is
// what the printer sets in print_error for an ordinary pause, including one
// requested over MQTT. It is not a fault.
const printErrorPausedByUser = 0x03008001

// fetchState tracks whether a cloud fetch for a given task id has already
// been attempted, so maybeFetchTaskDetail/maybeFetchTaskList don't refetch on
// every evaluate() tick or run overlapping requests for the same task.
type fetchState struct {
	taskId   string
	fetching bool
}

// shouldFetch reports whether a fetch for taskId should start, and if so
// marks fetching=true. Must be called with Monitor.mu held.
func (s *fetchState) shouldFetch(taskId string) bool {
	if s.taskId == taskId || s.fetching {
		return false
	}
	s.fetching = true
	return true
}

// done records the outcome of a fetch attempt for taskId. Must be called
// with Monitor.mu held.
func (s *fetchState) done(taskId string) {
	s.fetching = false
	s.taskId = taskId
}

// Config holds the Bambu-specific connection parameters.
type Config struct {
	Mode       string // "lan" | "cloud"
	Host       string
	Serial     string
	AccessCode string
	Region     string
	Username   string
	Password   string
	Token      string
}

type Monitor struct {
	printerName string
	printerUrl  string
	mode        string
	serial      string
	logger      *zap.SugaredLogger
	config      printer.MonitorConfig

	transport transport

	// cloudApiBase and cloudToken are set only in cloud mode; they gate and
	// authenticate cloud-only REST calls like task detail lookup. Empty in
	// LAN mode, which has no cloud account/token to call them with.
	cloudApiBase string
	cloudToken   string

	mu             sync.RWMutex
	cached         CachedPrint
	rawReport      map[string]json.RawMessage // full "print" object, merged key-by-key across deltas
	connected      bool
	lastReportTime time.Time

	registeredJobId    string
	allowNoRegPrint    bool
	jobPausedByMonitor bool

	taskDetail      *TaskDetail
	taskDetailFetch fetchState

	// taskListEntry gives a more accurate print start time (startTime, vs.
	// taskDetail's create_time which is queue/submission time) when
	// available. See maybeFetchTaskList.
	taskListEntry      *TaskListEntry
	taskListFetch      fetchState
	latestThumbnailUrl string // cover image URL from the current task's plate, if any

	state          printer.PrinterState
	errorDetail    *printer.ErrorInfo
	lastUpdateTime time.Time
	job            *printer.Job

	// synthetic job tracking
	printStartTime time.Time
	hasPrintStart  bool
	// printStartCorrected is true once printStartTime has been replaced with
	// the cloud's authoritative task creation time (see evaluate()); false
	// while it's still the progress-based estimate seeded at observation time.
	printStartCorrected bool
	// printStartIsEstimate is true when printStartTime was seeded from
	// estimateElapsedFromProgress (we first observed this print already in
	// progress, e.g. a restart) rather than at the print's actual beginning.
	// Gates whether the printStartTime correction below also needs to
	// rebaseline pausedDuration (see rebaselinePausedDuration).
	printStartIsEstimate bool

	// pausedDuration accumulates wall-clock time spent in printer.Pause during
	// the current print, so printElapsed() can exclude it (mirrors Klipper's
	// print_stats.print_duration, which excludes paused time; unlike
	// total_duration, which doesn't).
	pausedDuration time.Duration
	pauseStartedAt time.Time
	isPaused       bool

	// Identity of a print that has no cloud task/subtask id (e.g. started from
	// the SD card). See updateLocalJobId.
	localJobId      string
	localJobName    string
	localJobPercent int
	wasInPrint      bool // survives disconnects, unlike hasPrintStart

	commands commandTracker

	ctx        context.Context
	cancelFunc context.CancelFunc
}

// NewMonitor builds a Bambu monitor for the given connection config.
func NewMonitor(name string, bambuCfg Config, monConfig printer.MonitorConfig, logger *zap.SugaredLogger) (*Monitor, error) {
	m := &Monitor{
		printerName:     name,
		mode:            bambuCfg.Mode,
		serial:          bambuCfg.Serial,
		logger:          logger,
		config:          monConfig,
		allowNoRegPrint: true,
		state:           printer.Disconnected,
		lastUpdateTime:  time.Now(),
	}

	switch bambuCfg.Mode {
	case "", "lan":
		m.printerUrl = fmt.Sprintf("bambu-lan://%s", bambuCfg.Host)
		m.transport = newLANTransport(bambuCfg.Host, bambuCfg.Serial, bambuCfg.AccessCode, logger)
	case "cloud":
		m.printerUrl = "bambu-cloud://" + bambuCfg.Serial
		m.cloudApiBase, _ = getCloudUrls(bambuCfg.Region)

		var tr *mqttTransport
		var err error
		if bambuCfg.Token != "" {
			m.cloudToken = bambuCfg.Token
			tr, err = newCloudTransportWithToken(bambuCfg.Region, bambuCfg.Serial, bambuCfg.Username, bambuCfg.Token, logger)
		} else {
			tr, m.cloudToken, err = newCloudTransport(bambuCfg.Region, bambuCfg.Serial, bambuCfg.Username, bambuCfg.Password, logger)
		}
		if err != nil {
			return nil, err
		}
		m.transport = tr
	default:
		return nil, fmt.Errorf("unknown bambu mode %q", bambuCfg.Mode)
	}

	return m, nil
}

// ---- printer.Printer getters ----

func (m *Monitor) PrinterName() string { return m.printerName }
func (m *Monitor) PrinterType() string {
	if m.mode == "cloud" {
		return "bambu-cloud"
	}
	return "bambu-lan"
}
func (m *Monitor) PrinterUrl() string { return m.printerUrl }

func (m *Monitor) Config() printer.MonitorConfig { return m.config }

func (m *Monitor) State() printer.PrinterState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.state
}

func (m *Monitor) LastUpdateTime() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastUpdateTime
}

// Message returns why the last pause/resume/stop command failed, or "". Bambu
// itself has no display-message equivalent to Klipper's webhooks/print_stats
// messages.
func (m *Monitor) Message() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.commands.failure
}

func (m *Monitor) ErrorDetail() *printer.ErrorInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.errorDetail
}

func (m *Monitor) Job() *printer.Job {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.job
}

// RawReport returns the full "print" object from the MQTT report, verbatim
// and merged across every delta seen so far (Bambu only sends changed keys
// per message, so a single message is incomplete on its own). Field names and
// shapes are whatever the device actually sends — this intentionally does not
// go through CachedPrint/PrintReport, which only model the small subset of
// fields the state machine needs. Implements printer.RawReporter.
func (m *Monitor) RawReport() any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rawReport
}

func (m *Monitor) RegisteredJobId() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.registeredJobId
}

func (m *Monitor) AllowNoRegPrint() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.allowNoRegPrint
}

func (m *Monitor) JobPausedByMonitor() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.jobPausedByMonitor
}

func (m *Monitor) SetRegisteredJobId(jobId string) {
	m.mu.Lock()
	m.registeredJobId = jobId
	m.mu.Unlock()
}

func (m *Monitor) SetAllowNoRegPrint(allow bool) {
	m.mu.Lock()
	m.allowNoRegPrint = allow
	m.mu.Unlock()
}

// ---- lifecycle ----

func (m *Monitor) Start(ctx context.Context) {
	if m.ctx != nil {
		return
	}

	ctx, cancel := context.WithCancel(ctx)
	m.ctx = ctx
	m.cancelFunc = cancel

	m.transport.SetHandlers(m.onReport, m.onConnect, m.onDisconnect)
	if err := m.transport.Connect(); err != nil {
		m.logger.Errorf("bambu connect error: %s", err)
	}

	ticker := time.NewTicker(evaluateInterval)
	go func() {
		for {
			select {
			case <-ctx.Done():
				ticker.Stop()
				return
			case <-ticker.C:
				m.evaluate()
			}
		}
	}()
}

func (m *Monitor) Stop() {
	if m.ctx != nil {
		m.cancelFunc()
		m.transport.Close()
		m.ctx = nil
		m.cancelFunc = nil
	}
}

// ---- transport callbacks ----

func (m *Monitor) onReport(env *ReportEnvelope, raw []byte) {
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	m.connected = true
	m.lastReportTime = now

	// Replies to commands (ours or another client's) share the topic and the
	// "print" object with status reports, and can carry fields such as task_id
	// for a job that hasn't started. Only status reports describe the state.
	if env.Print != nil && env.Print.Command != nil && *env.Print.Command != "push_status" {
		if m.commands.handleReply(env.Print, now) {
			m.logger.Errorf("bambu %s", m.commands.failure)
		}
		return
	}

	m.cached.merge(env.Print)
	m.mergeRawReport(raw)
}

// mergeRawReport merges the "print" object's top-level keys from a raw MQTT
// payload into m.rawReport, overwriting any key present in this message
// (Bambu deltas resend a whole sub-object, e.g. "ams", when any part of it
// changes — there's no deeper merge to do). Must be called with m.mu held.
func (m *Monitor) mergeRawReport(raw []byte) {
	var envelope struct {
		Print map[string]json.RawMessage `json:"print"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Print == nil {
		return
	}

	if m.rawReport == nil {
		m.rawReport = make(map[string]json.RawMessage, len(envelope.Print))
	}
	for k, v := range envelope.Print {
		m.rawReport[k] = v
	}
}

func (m *Monitor) onConnect() {
	m.logger.Infoln("bambu mqtt connected; requesting full status")
	m.mu.Lock()
	m.connected = true
	m.mu.Unlock()
	// Ask for a full report so the cache is seeded before deltas arrive.
	if err := m.transport.Publish(newPushAll()); err != nil {
		m.logger.Warnf("pushall failed: %s", err)
	}
}

func (m *Monitor) onDisconnect(_ error) {
	m.mu.Lock()
	m.connected = false
	m.mu.Unlock()
}

// ---- state evaluation + enforcement policy ----

// evaluate maps the cached Bambu state onto the neutral model and runs the
// job-authorization enforcement policy. It mirrors the moonraker monitor's
// update() semantics (pause/cancel/resume) over MQTT commands. Commands are
// computed under the lock and issued afterwards so we never publish while
// holding it.
func (m *Monitor) evaluate() {
	m.mu.Lock()
	m.lastUpdateTime = time.Now()

	// No fresh report within staleThreshold: treat as disconnected rather than
	// keep reporting the last-known state forever (covers a half-open TCP
	// connection paho hasn't noticed yet). hasPrintStart is reset so a
	// reconnect mid-print re-seeds printStartTime via estimateElapsedFromProgress
	// below instead of resuming a stale one; pausedDuration/isPaused are left
	// alone since they'll simply resume being derived once reconnected.
	if !m.connected || time.Since(m.lastReportTime) > staleThreshold {
		m.state = printer.Disconnected
		m.job = nil
		m.errorDetail = nil
		m.hasPrintStart = false
		m.mu.Unlock()
		return
	}

	// Snapshot m.cached once: everything below reads from this local copy
	// rather than m.cached directly, so the rest of evaluate() (and the
	// static functions it calls) sees one consistent view even though
	// nothing else can mutate m.cached while the lock is held.
	cached := m.cached

	hasFault := cached.PrintError != 0 && cached.PrintError != printErrorPausedByUser
	if hasFault {
		code := cached.PrintError
		m.errorDetail = &printer.ErrorInfo{Code: &code}
	} else {
		m.errorDetail = nil
	}

	// Map gcode_state -> neutral state. rawState reflects whether the printer
	// is actually mid-job (RUNNING/PAUSE/PREPARE/SLICING) regardless of
	// print_error; it drives inPrint, so CurrentJob/progress tracking keeps
	// going even while errored — a fault doesn't mean the job disappeared.
	// The publicly-reported state, on the other hand, must surface a nonzero
	// print_error as printer.Error even if gcode_state itself is "PAUSE"
	// (e.g. an AMS/filament fault auto-pausing the print) rather than a
	// plain user-initiated pause. The enforcement policy below uses rawState,
	// so a fault code can't be used to slip past it.
	rawState := mapState(cached.GcodeState)
	if rawState == printer.Printing && cached.McPercent == 0 && cached.LayerNum == 0 {
		rawState = printer.PrePrint
	}

	state := rawState
	if hasFault && (rawState == printer.Printing || rawState == printer.Pause) {
		state = printer.Error
	}
	m.state = state

	now := time.Now()
	if m.commands.settle(rawState, now) {
		m.logger.Errorf("bambu %s", m.commands.failure)
	}

	// Track the start of a print so we can measure elapsed time and synthesize
	// a stable job id. If we're only observing the print now (e.g. this
	// process just (re)started mid-print), seed printStartTime from an
	// estimate based on progress/remaining-time rather than "now", so
	// print_duration doesn't reset to zero on every restart.
	inPrint := isInPrint(rawState)
	if inPrint {
		if !m.hasPrintStart {
			estimatedElapsed := estimateElapsedFromProgress(cached)
			m.printStartTime = time.Now().Add(-estimatedElapsed)
			m.hasPrintStart = true
			m.printStartCorrected = false
			m.printStartIsEstimate = estimatedElapsed > 0
			m.pausedDuration = 0
			m.isPaused = false
		}
	} else {
		m.hasPrintStart = false
		m.pausedDuration = 0
		m.isPaused = false
	}

	// Track time spent paused so printElapsed() can exclude it. This follows
	// rawState: a print that keeps running with a print_error set is still
	// making progress, and stopping its clock would keep it under
	// NoPauseDuration forever.
	if rawState == printer.Pause {
		if !m.isPaused {
			m.pauseStartedAt = time.Now()
			m.isPaused = true
		}
	} else if m.isPaused {
		m.pausedDuration += time.Since(m.pauseStartedAt)
		m.isPaused = false
	}

	// TODO: check this
	// Cloud only: once cloud data is available, replace the progress-based
	// estimate with an authoritative time, which (unlike our in-memory
	// estimate) survives a restart exactly. Prefer the task-list entry's
	// startTime (real print start) over task-detail's create_time
	// (queue/submission time, which can differ if there was a slicing/queue
	// delay) — fall back to create_time if there's no list match yet, since
	// the list endpoint's schema is unverified against real traffic.
	if m.hasPrintStart && !m.printStartCorrected {
		if entry := currentTaskListEntry(m.taskListEntry, cached); entry != nil {
			if t, err := time.Parse(time.RFC3339, entry.StartTime); err == nil {
				m.printStartTime = t
				m.printStartCorrected = true
				if m.printStartIsEstimate {
					m.pausedDuration = rebaselinePausedDuration(m.printStartTime, cached)
				}
			}
		}
	}
	if m.hasPrintStart && !m.printStartCorrected {
		if detail := matchingTaskDetail(m.taskDetail, cached); detail != nil {
			if t, err := time.Parse(TaskDetailTimeLayout, detail.CreateTime); err == nil {
				m.printStartTime = t
				m.printStartCorrected = true
				if m.printStartIsEstimate {
					m.pausedDuration = rebaselinePausedDuration(m.printStartTime, cached)
				}
			}
		}
	}

	m.updateLocalJobId(cached, inPrint)

	// elapsed must be computed after the printStartTime correction above (it
	// feeds both buildJob's PrintDuration/TotalDuration and the enforcement
	// policy's NoPauseDuration check below), and buildJob needs it precomputed
	// since buildJob itself takes no receiver and can't call printElapsed.
	elapsed := printElapsed(m.hasPrintStart, m.printStartTime, m.pausedDuration, m.isPaused, m.pauseStartedAt)
	m.job, m.latestThumbnailUrl = buildJob(cached, state, inPrint, m.taskDetail, m.taskListEntry, m.printStartTime, elapsed, m.localJobId)

	// Clear the registration once the job is no longer running or no longer
	// matches (mirrors the moonraker monitor behaviour). The outer condition
	// is a cheap short-circuit; the inner one is the actual guard, since a
	// finished/absent job with an empty registeredJobId (nothing to clear)
	// should be a no-op rather than redundantly assigning "".
	if m.job == nil || m.job.Status != "in_progress" || m.job.JobId != m.registeredJobId {
		if m.registeredJobId != "" && (m.job == nil || m.job.JobId != m.registeredJobId) {
			m.registeredJobId = ""
		}
	}

	// Enforcement policy: pause/cancel a print that isn't authorized
	// (registeredJobId set and mismatched, and allowNoRegPrint is false).
	// Mirrors the moonraker monitor's equivalent policy so both backends
	// behave the same way for the controller/hub integration.
	printerShouldPrint := m.allowNoRegPrint || m.registeredJobId != ""
	progress := float32(cached.McPercent) / 100

	var wantCancel, wantPause, wantResume bool

	if rawState == printer.Printing && !printerShouldPrint {
		m.logger.Infoln("Printer should not print now!!")

		// Pause once the unauthorized print has run long enough or gotten far
		// enough along (whichever threshold is configured) — jobPausedByMonitor
		// latches so the actual pause command (issued below, outside the lock)
		// keeps getting retried on every subsequent tick until it succeeds.
		if elapsed > m.config.NoPauseDuration ||
			(m.config.ShouldPauseProgress > 0 && progress >= m.config.ShouldPauseProgress) {
			m.jobPausedByMonitor = true
		}

		// Cancelling is a separate, stricter threshold from pausing — an
		// unauthorized print can be left paused indefinitely (ShouldPauseProgress)
		// or actively killed (ShouldCancelProgress) depending on config.
		if m.config.ShouldCancelProgress > 0 && progress >= m.config.ShouldCancelProgress {
			wantCancel = true
		}
	}

	// Pause only while still Printing (not once already paused). Bambu has no
	// M117-equivalent, so the pause/will-pause display messages are
	// intentionally not shown.
	if rawState == printer.Printing && !printerShouldPrint && m.jobPausedByMonitor {
		wantPause = true
	}

	// Once authorization is restored, undo our own pause. The latch is kept
	// until the printer has actually left Pause, so a failed resume is retried
	// and a pause that is still in flight gets undone when it lands. A print
	// that also has a real fault is not resumed until the fault is cleared.
	if m.jobPausedByMonitor && printerShouldPrint {
		if rawState == printer.Pause {
			wantResume = !hasFault
		} else if !m.commands.isPending(cmdPause) {
			m.jobPausedByMonitor = false
		}
	}
	if printerShouldPrint && m.commands.failedCommand != cmdResume {
		m.commands.clearFailure()
	}

	command, seq := m.nextCommand(wantCancel, wantPause, wantResume, now)

	m.mu.Unlock()

	// Cloud-only: kick off a task-detail/task-list fetch if the task id
	// changed. Cheap no-op for LAN mode and once cached for this task.
	m.maybeFetchTaskDetail(cached.TaskID)
	m.maybeFetchTaskList(cached.TaskID)

	// Issue the command outside the lock.
	if command != "" {
		m.logger.Infof("Sending %s command", command)
		if err := m.transport.Publish(newCommand(seq, command)); err != nil {
			m.logger.Errorf("Failed to send %s command: %s", command, err)
			m.mu.Lock()
			m.commands.fail(seq, err.Error(), time.Now())
			m.mu.Unlock()
		}
	}
}

// nextCommand picks the command to send on this tick, if any. Cancelling wins
// over pausing, but pausing is still tried when the printer refuses to cancel.
// Must be called with m.mu held.
func (m *Monitor) nextCommand(wantCancel, wantPause, wantResume bool, now time.Time) (command, seq string) {
	for _, c := range []struct {
		name string
		want bool
	}{{cmdStop, wantCancel}, {cmdPause, wantPause}, {cmdResume, wantResume}} {
		if !c.want {
			continue
		}
		if m.commands.isPending(c.name) {
			return "", ""
		}
		if seq, ok := m.commands.begin(c.name, now); ok {
			return c.name, seq
		}
	}
	return "", ""
}

// updateLocalJobId maintains the id used for prints that carry no cloud
// task/subtask id: Bambu reports both as "0" for these. The id is fixed when a
// print starts and kept after it ends, so the hub sees one job from start to
// finish, while printing the same file again yields a new id (and so needs a
// new registration).
//
// The report has nothing that identifies such a print, so if this process
// restarts mid-print the job gets a new id. That errs on the side of asking
// for registration again rather than authorizing the wrong print.
//
// Must be called with m.mu held.
func (m *Monitor) updateLocalJobId(cached CachedPrint, inPrint bool) {
	// gcode_file is cleared when the print ends; subtask_name is not.
	name := cached.SubtaskName
	if name == "" {
		name = cached.GcodeFile
	}

	isNew := m.localJobId == "" || (name != "" && name != m.localJobName)
	if inPrint && !m.wasInPrint {
		isNew = true
	}
	// Progress never goes back within a print, so this is a reprint whose start
	// we missed (e.g. while disconnected). mc_percent still holds the previous
	// print's value during PREPARE, so it only counts once running.
	percent := 0
	if cached.GcodeState == "RUNNING" || cached.GcodeState == "PAUSE" {
		percent = cached.McPercent
	}
	if inPrint && percent < m.localJobPercent {
		isNew = true
	}

	if isNew {
		var seenAt time.Time // left zero for a print that had ended before we saw it
		if inPrint {
			seenAt = time.Now()
		}
		m.localJobName = name
		m.localJobId = hashJobId(m.serial, name, seenAt)
	}
	m.localJobPercent = percent
	m.wasInPrint = inPrint
}

// maybeFetchTaskDetail fetches richer task metadata from the Bambu cloud API
// when taskId has changed since the last attempt. Cloud-only: no-op for LAN
// mode (cloudApiBase is empty there). Fetches once per task id and caches the
// result (or the failure, to avoid hammering the API) until the task id
// changes again.
func (m *Monitor) maybeFetchTaskDetail(taskId string) {
	if m.cloudApiBase == "" || taskId == "" || taskId == "0" {
		return
	}

	m.mu.Lock()
	if !m.taskDetailFetch.shouldFetch(taskId) {
		m.mu.Unlock()
		return
	}
	token := m.cloudToken
	m.mu.Unlock()

	go func() {
		detail, err := fetchTaskDetail(m.ctx, m.cloudApiBase, token, taskId)

		m.mu.Lock()
		m.taskDetailFetch.done(taskId)
		if err != nil {
			m.logger.Warnf("bambu task detail fetch failed: %s", err)
		} else {
			m.taskDetail = detail
		}
		m.mu.Unlock()
	}()
}

// maybeFetchTaskList fetches the account's task list from the Bambu cloud API
// when taskId has changed since the last attempt, to find the entry matching
// the current task/device for a more accurate print start time than
// taskDetail's create_time. Cloud-only; fails soft (logs and leaves
// taskListEntry nil) since this endpoint's schema is unverified against real
// traffic — callers must fall back to taskDetail when there's no match.
func (m *Monitor) maybeFetchTaskList(taskId string) {
	if m.cloudApiBase == "" || taskId == "" || taskId == "0" {
		return
	}

	m.mu.Lock()
	if !m.taskListFetch.shouldFetch(taskId) {
		m.mu.Unlock()
		return
	}
	token := m.cloudToken
	serial := m.serial
	m.mu.Unlock()

	go func() {
		list, err := fetchTaskList(m.ctx, m.cloudApiBase, token)

		m.mu.Lock()
		m.taskListFetch.done(taskId)
		if err != nil {
			m.logger.Warnf("bambu task list fetch failed: %s", err)
		} else {
			m.taskListEntry = matchingTaskListEntry(list, serial, taskId)
		}
		m.mu.Unlock()
	}()
}

// matchingTaskListEntry finds the entry for the given device serial/task id
// in a task-list response. Returns nil if list is nil (fetch failed) or no
// entry matches.
func matchingTaskListEntry(list *TaskListResponse, serial, taskId string) *TaskListEntry {
	if list == nil {
		return nil
	}
	for i := range list.Hits {
		entry := &list.Hits[i]
		if entry.DeviceId == serial && strconv.FormatInt(entry.Id, 10) == taskId {
			return entry
		}
	}
	return nil
}

// mapState maps a Bambu gcode_state to the neutral PrinterState.
func mapState(gcodeState string) printer.PrinterState {
	switch gcodeState {
	case "IDLE", "FINISH":
		return printer.Ready
	case "PREPARE", "SLICING":
		return printer.PrePrint
	case "RUNNING":
		return printer.Printing
	case "PAUSE":
		return printer.Pause
	case "FAILED":
		return printer.Error
	default:
		return printer.Unknown
	}
}

// printElapsed returns wall-clock time since the print started, excluding
// time spent in printer.Pause (mirrors Klipper's print_stats.print_duration).
func printElapsed(hasPrintStart bool, printStartTime time.Time, pausedDuration time.Duration, isPaused bool, pauseStartedAt time.Time) time.Duration {
	if !hasPrintStart {
		return 0
	}

	elapsed := time.Since(printStartTime) - pausedDuration
	if isPaused {
		elapsed -= time.Since(pauseStartedAt)
	}
	if elapsed < 0 {
		elapsed = 0
	}
	return elapsed
}

// rebaselinePausedDuration reconciles pausedDuration with a newly-corrected
// printStartTime, returning the new value. Only meaningful when
// printStartTime was seeded from an estimate (printStartIsEstimate) rather
// than observed at the print's actual beginning — in that case our own
// pausedDuration tracking can't reflect whatever pause history happened
// before we started observing, so it's backfilled to match a fresh
// estimateElapsedFromProgress at this instant. pausedDuration then resumes
// accumulating normally via isPaused transitions for any future pauses.
func rebaselinePausedDuration(printStartTime time.Time, cached CachedPrint) time.Duration {
	wallClockSinceStart := time.Since(printStartTime)
	estimatedElapsed := estimateElapsedFromProgress(cached)

	paused := wallClockSinceStart - estimatedElapsed
	if paused < 0 {
		paused = 0
	}
	return paused
}

// estimateElapsedFromProgress back-derives an approximate elapsed print time
// from the firmware-reported remaining time and percent complete, assuming
// remaining time scales linearly with the remaining progress fraction
// (elapsed/remaining ≈ percent/(1-percent)). Used only to seed printStartTime
// when a print is first observed already in progress (e.g. this process just
// restarted) — there is no field in Bambu's report that gives elapsed/start
// time directly. Returns 0 when the inputs are missing or too close to 100%
// for the estimate to be numerically stable.
func estimateElapsedFromProgress(cached CachedPrint) time.Duration {
	if cached.McRemainingTime <= 0 || cached.McPercent <= 0 || cached.McPercent >= 99 {
		return 0
	}

	remaining := time.Duration(cached.McRemainingTime) * time.Minute
	p := float64(cached.McPercent) / 100

	elapsed := time.Duration(float64(remaining) * p / (1 - p))
	if elapsed < 0 {
		elapsed = 0
	}
	return elapsed
}

// buildJob computes the neutral job for the controller/web integration.
// Bambu has no local job history, so this reflects only the current/last-seen
// print. Identity/outcome fields (JobId/Name/Status/StartTime/EndTime/
// ContentId/HasThumbnail) are set whenever cached.GcodeState is recognized;
// live progress fields (Progress/PrintDuration/TotalDuration/
// EstimatedRemaining) are additionally set only while inPrint — EstimatedRemaining
// is sourced directly from Bambu's firmware-reported remaining time
// (cached.McRemainingTime) when available, falling back to scaling the cloud
// task's predicted total by the remaining progress fraction.
func buildJob(cached CachedPrint, state printer.PrinterState, inPrint bool, taskDetail *TaskDetail, taskListEntry *TaskListEntry, printStartTime time.Time, printDuration time.Duration, localJobId string) (job *printer.Job, thumbnailUrl string) {
	var status string
	switch cached.GcodeState {
	case "RUNNING", "PAUSE", "PREPARE", "SLICING":
		status = "in_progress"
	case "FINISH":
		status = "completed"
	case "FAILED":
		status = "quit"
	default:
		return nil, ""
	}

	jobId, ok := currentJobId(cached)
	if !ok {
		jobId = localJobId
	}

	// This comparison only ever matches when jobId came from a real cloud
	// task id (jobIdTaskPrefix) — a subtask-only/hash-based jobId can never
	// equal "task:"+taskDetail.JobId by construction, which is correct:
	// taskDetail is keyed by the real task id, so it doesn't make sense to
	// match it against a local-only subtask/hash id anyway.
	filename := cached.GcodeFile

	// If the cached GcodeFile is empty, fall back to the subtask name.
	if filename == "" {
		filename = cached.SubtaskName
	}

	if taskDetail != nil &&
		jobIdTaskPrefix+strconv.FormatInt(taskDetail.JobId, 10) == jobId && taskDetail.Name != "" {
		filename = taskDetail.Name
	}

	job = &printer.Job{
		JobId:  jobId,
		Name:   filename,
		Status: status,
		// ContentId is intentionally left empty: Bambu has no content-hash
		// concept equivalent to Moonraker's slicer-computed file UUID.
	}

	// Zero when the print had already ended before we first saw it.
	if !printStartTime.IsZero() {
		job.StartTime = &printStartTime
	}

	if detail := matchingTaskDetail(taskDetail, cached); detail != nil {
		if detail.Name != "" {
			job.Name = detail.Name
		}
		if plate := detail.currentPlate(); plate != nil && plate.Thumbnail.Url != "" {
			thumbnailUrl = plate.Thumbnail.Url
			job.HasThumbnail = true
		}
	}

	// EndTime comes from the task-list entry, not TaskDetail.UpdateTime — see
	// BAMBU_CLOUD_TIMESTAMP_ISSUE.md: UpdateTime is when the cloud record was
	// last written (e.g. thumbnail reprocessing), not when the print ended,
	// and it's also an unlabeled local time rather than UTC.
	if entry := currentTaskListEntry(taskListEntry, cached); entry != nil {
		if t, err := time.Parse(time.RFC3339, entry.EndTime); err == nil {
			job.EndTime = &t
		}
	}

	if !inPrint {
		return job, thumbnailUrl
	}

	progress := float32(cached.McPercent) / 100

	var estimatedRemaining *time.Duration
	if cached.McRemainingTime > 0 {
		v := time.Duration(cached.McRemainingTime) * time.Minute
		estimatedRemaining = &v
	} else if detail := matchingTaskDetail(taskDetail, cached); detail != nil {
		if plate := detail.currentPlate(); plate != nil && plate.Prediction > 0 {
			v := time.Duration(float32(plate.Prediction)*(1-progress)) * time.Second
			if v < 0 {
				v = 0
			}
			estimatedRemaining = &v
		}
	}

	totalDuration := printDuration
	if estimatedRemaining != nil {
		totalDuration = printDuration + *estimatedRemaining
	}

	var estimatedRemainingSec *printer.Seconds
	if estimatedRemaining != nil {
		v := printer.Seconds(estimatedRemaining.Seconds())
		estimatedRemainingSec = &v
	}

	printDurationSec := printer.Seconds(printDuration.Seconds())
	totalDurationSec := printer.Seconds(totalDuration.Seconds())

	job.Progress = &progress
	job.PrintDuration = &printDurationSec
	job.TotalDuration = &totalDurationSec
	job.EstimatedRemaining = estimatedRemainingSec

	return job, thumbnailUrl
}

// matchingTaskDetail returns detail only if it corresponds to the currently
// observed task id, so a stale detail from a previous job is never applied
// to the current one.
func matchingTaskDetail(detail *TaskDetail, cached CachedPrint) *TaskDetail {
	if detail == nil || cached.TaskID == "" {
		return nil
	}
	if strconv.FormatInt(detail.JobId, 10) != cached.TaskID {
		return nil
	}
	return detail
}

// currentTaskListEntry returns entry only if it corresponds to the currently
// observed task id — taskListEntry is only refetched when the task id
// changes, so it can briefly still hold the previous task's entry while that
// fetch is in flight (mirrors matchingTaskDetail's staleness guard).
func currentTaskListEntry(entry *TaskListEntry, cached CachedPrint) *TaskListEntry {
	if entry == nil || cached.TaskID == "" {
		return nil
	}
	if strconv.FormatInt(entry.Id, 10) != cached.TaskID {
		return nil
	}
	return entry
}

// currentJobId derives a stable id for the current print, preferring the
// cloud task/subtask ids when present.
//
// JobId needs to be a stable string — it's compared against RegisteredJobId
// every tick for the authorization policy, and read by the controller as the
// job's identity when reporting to the hub — so it can't just be something
// like time.Now() that changes on every call.
// jobIdTaskPrefix/jobIdSubtaskPrefix/jobIdHashPrefix tag the front of every
// id currentJobId/hashJobId produce, so the id string itself reveals
// which cached field it came from (e.g. for logs, or telling apart a real
// cloud task id from a local-only subtask id at a glance) rather than needing
// a side channel.
const (
	jobIdTaskPrefix    = "task:"
	jobIdSubtaskPrefix = "subtask:"
	jobIdHashPrefix    = "hash:"
)

func currentJobId(cached CachedPrint) (id string, ok bool) {
	if cached.TaskID != "" && cached.TaskID != "0" {
		return jobIdTaskPrefix + cached.TaskID, true
	}
	if cached.SubtaskID != "" && cached.SubtaskID != "0" {
		return jobIdSubtaskPrefix + cached.SubtaskID, true
	}
	return "", false
}

// hashJobId derives an id for a print without cloud ids. See updateLocalJobId.
func hashJobId(serial, name string, seenAt time.Time) string {
	sum := sha1.Sum([]byte(serial + "|" + name + "|" + strconv.FormatInt(seenAt.UnixNano(), 10)))
	return jobIdHashPrefix + hex.EncodeToString(sum[:8])
}
