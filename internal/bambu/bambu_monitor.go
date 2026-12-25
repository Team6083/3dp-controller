package bambu

import (
	"3dp-controller/internal/printer"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Compile-time assertion that *Monitor satisfies printer.Printer.
var _ printer.Printer = (*Monitor)(nil)

// staleThreshold is how long without a status report or probe reply before the
// printer is considered disconnected (covers half-open TCP that paho hasn't
// noticed, and a printer that dropped off the cloud broker).
const staleThreshold = 30 * time.Second

// An idle printer can go without a status report for longer than staleThreshold
// (a P2S was seen quiet for 60s), so after probeAfter of silence it is asked for
// a sign of life, every probeInterval until it answers.
const (
	probeAfter    = 15 * time.Second
	probeInterval = 5 * time.Second
)

// evaluateInterval matches the moonraker monitor's state cadence.
const evaluateInterval = 2 * time.Second

// printErrorPausedByUser (HMS 0300-8001, "Printing was paused by the user") is
// what the printer sets in print_error for an ordinary pause, including one
// requested over MQTT. It is not a fault.
const printErrorPausedByUser = 0x03008001

// pushAllInterval limits how often a full report is requested while waiting for
// one: generating it is expensive for the smaller printers.
const pushAllInterval = time.Minute

// A cloud lookup that fails or comes back incomplete is retried this often.
const (
	fetchRetryDelay  = time.Minute
	fetchMaxAttempts = 5
)

// fetchState decides when to run a cloud lookup, so that evaluate() neither
// repeats a finished one nor runs overlapping ones. All methods must be called
// with Monitor.mu held.
type fetchState struct {
	key      string // what is being looked up; a new key starts over
	fetching bool
	done     bool
	attempts int
	retryAt  time.Time
}

// begin reports whether to look up key now.
func (s *fetchState) begin(key string, now time.Time) bool {
	if s.fetching {
		return false
	}
	if s.key != key {
		*s = fetchState{key: key}
	}
	if s.done || s.attempts >= fetchMaxAttempts || now.Before(s.retryAt) {
		return false
	}
	s.fetching = true
	s.attempts++
	s.retryAt = now.Add(fetchRetryDelay)
	return true
}

func (s *fetchState) finish(complete bool) {
	s.fetching = false
	s.done = complete
}

// Config holds the Bambu-specific connection parameters.
type Config struct {
	Mode   string // "lan" | "cloud"
	Serial string

	// LAN mode.
	Host       string
	AccessCode string

	// Cloud mode. Printers on the same Bambu account share one Account.
	Account *Account
}

type Monitor struct {
	printerName string
	printerUrl  string
	mode        string
	serial      string
	logger      *zap.SugaredLogger
	config      printer.MonitorConfig

	transport transport

	// account is set only in cloud mode; it authenticates MQTT and gates
	// cloud-only REST calls like task detail lookup.
	account *Account

	mu             sync.RWMutex
	cached         CachedPrint
	rawReport      map[string]json.RawMessage // full "print" object, merged key-by-key across deltas
	connected      bool
	lastReportTime time.Time // last status report or probe reply
	nextProbeAt    time.Time
	sending        bool // a background request is in flight; see sendInBackground

	// lastStatusTime is the last status report. A probe reply doesn't count: it
	// shows that the printer is online, not that the cached state is current.
	lastStatusTime time.Time
	// needsRefresh is set when status reports have been missing for too long to
	// act on the cached state. Only a full report clears it.
	needsRefresh bool
	// refreshWanted is set when something about the print changes while
	// needsRefresh is set: the cache may be wrong about what is going on, e.g.
	// still say idle because the report that a print started got lost.
	refreshWanted bool

	// synced is false until a full report arrives after connecting or after a
	// gap in the reports. Deltas sent meanwhile are lost, so the cache can't be
	// trusted, let alone acted on, before that.
	synced bool
	// resynced is set by that full report, for the next evaluate().
	resynced      bool
	nextPushAllAt time.Time

	registeredJobId    string
	allowNoRegPrint    bool
	jobPausedByMonitor bool

	taskDetail      *TaskDetail
	taskDetailFetch fetchState

	// taskListEntry has the real start and end times of the print.
	taskListEntry      *TaskListEntry
	taskListFetch      fetchState
	latestThumbnailUrl string // cover image URL from the current task's plate, if any

	state          printer.PrinterState
	errorDetail    *printer.ErrorInfo
	lastUpdateTime time.Time
	job            *printer.Job

	// Tracking of the current print; see trackJob.
	jobKey         string // cloud job id, or name for a print without one
	wasInPrint     bool   // survives disconnects
	printStartTime time.Time
	stalePercent   int // mc_percent left over from the previous print, or -1
	lastPercent    int

	// printed is how long the current print has actually been printing: like
	// Klipper's print_duration, without preparation and pauses.
	printed      time.Duration
	printingFrom time.Time // last evaluate() that saw it printing, or zero

	// Identity of a print that has no cloud task/subtask id (e.g. started from
	// the SD card).
	localJobId string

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
		stalePercent:    -1,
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
		if bambuCfg.Account == nil {
			return nil, fmt.Errorf("bambu cloud mode needs an account")
		}
		m.account = bambuCfg.Account
		m.transport = newCloudTransport(bambuCfg.Account, bambuCfg.Serial, logger)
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

// Message returns why the last pause/resume/stop command failed or why the
// cloud account can't log in, or "". Bambu
// itself has no display-message equivalent to Klipper's webhooks/print_stats
// messages.
func (m *Monitor) Message() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.state == printer.Disconnected && m.account != nil {
		return m.account.Problem()
	}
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
	return maps.Clone(m.rawReport)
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
	m.mu.Lock()
	if m.ctx != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	m.ctx = ctx
	m.cancelFunc = cancel
	m.mu.Unlock()

	m.transport.SetHandlers(m.onReport, m.onConnect, m.onDisconnect)
	if err := m.transport.Connect(ctx); err != nil {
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
	m.mu.Lock()
	cancel := m.cancelFunc
	m.ctx = nil
	m.cancelFunc = nil
	m.mu.Unlock()

	if cancel != nil {
		cancel()
		m.transport.Close()
	}
}

// ---- transport callbacks ----

func (m *Monitor) onReport(env *ReportEnvelope, raw []byte) {
	now := time.Now()

	m.mu.Lock()
	defer m.mu.Unlock()

	if env.Print == nil {
		// Not about printing, but a probe reply shows that the printer is there.
		if env.Info != nil && env.Info.Command == "get_version" {
			m.markAlive(now)
		}
		return
	}

	// Replies to commands (ours or another client's) share the topic and the
	// "print" object with status reports, and can carry fields such as task_id
	// for a job that hasn't started. Only status reports describe the state.
	if env.Print.Command != nil && *env.Print.Command != "push_status" {
		if m.commands.handleReply(env.Print, now) {
			m.logger.Errorf("bambu %s", m.commands.failure)
		}
		return
	}

	m.markAlive(now)
	m.checkStatusAge(now)
	m.lastStatusTime = now

	full := env.Print.isFull()
	if !m.synced && !full {
		return
	}
	if full && (!m.synced || m.needsRefresh) {
		m.cached = CachedPrint{}
		m.rawReport = nil
		m.synced = true
		m.resynced = true
		m.needsRefresh = false
		m.refreshWanted = false
	}
	before := m.cached
	m.cached.merge(env.Print)
	if m.needsRefresh && m.cached.printChanged(before) {
		m.refreshWanted = true
	}
	m.mergeRawReport(raw)
}

// markAlive records a message that shows the printer is online. After too long
// a gap the cache is no longer trusted: the printer itself may have been offline
// while we stayed connected to the cloud broker. Must be called with m.mu held.
func (m *Monitor) markAlive(now time.Time) {
	if now.Sub(m.lastReportTime) > staleThreshold {
		m.synced = false
	}
	m.lastReportTime = now
}

// checkStatusAge notices when the last status report is too old to act on. Must
// be called with m.mu held.
func (m *Monitor) checkStatusAge(now time.Time) (recent bool) {
	recent = now.Sub(m.lastStatusTime) <= staleThreshold
	if !recent {
		m.needsRefresh = true
	}
	return recent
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
	m.synced = false
	m.nextPushAllAt = time.Now().Add(pushAllInterval)
	m.mu.Unlock()
	m.requestFullReport()
}

func (m *Monitor) requestFullReport() {
	if err := m.transport.Publish(newPushAll()); err != nil {
		m.logger.Warnf("pushall failed: %s", err)
	}
}

func (m *Monitor) onDisconnect(_ error) {
	m.mu.Lock()
	m.connected = false
	m.synced = false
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
	now := time.Now()
	m.lastUpdateTime = now

	// Without fresh, complete reports treat the printer as disconnected rather
	// than report, or act on, a state that may be long gone. What we know about
	// the current print is kept for when it comes back.
	if now.Sub(m.lastReportTime) > staleThreshold {
		m.synced = false
	}
	if !m.connected || !m.synced {
		m.state = printer.Disconnected
		m.job = nil
		m.errorDetail = nil
		m.printingFrom = time.Time{}

		needFull := m.connected && !now.Before(m.nextPushAllAt)
		if needFull {
			m.nextPushAllAt = now.Add(pushAllInterval)
		}
		m.mu.Unlock()
		if needFull {
			m.requestFullReport()
		}
		return
	}

	statusRecent := m.checkStatusAge(now)

	// At most one background request at a time.
	var request any
	if !m.sending && now.Sub(m.lastReportTime) >= probeAfter && !now.Before(m.nextProbeAt) {
		m.nextProbeAt = now.Add(probeInterval)
		request = newGetVersion()
	}

	// Snapshot m.cached once: everything below reads from this local copy
	// rather than m.cached directly, so the rest of evaluate() (and the
	// static functions it calls) sees one consistent view even though
	// nothing else can mutate m.cached while the lock is held.
	cached := m.cached

	resynced := m.resynced
	m.resynced = false
	m.trackJob(&cached, resynced, now)

	hasFault := cached.PrintError != 0 && cached.PrintError != printErrorPausedByUser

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

	m.errorDetail = nil
	if hasFault && state == printer.Error {
		code := cached.PrintError
		m.errorDetail = &printer.ErrorInfo{Code: &code}
	}

	if m.commands.settle(rawState, now) {
		m.logger.Errorf("bambu %s", m.commands.failure)
	}

	if rawState == printer.Printing && statusRecent {
		if !m.printingFrom.IsZero() {
			m.printed += now.Sub(m.printingFrom)
		}
		m.printingFrom = now
	} else {
		m.printingFrom = time.Time{}
	}

	m.job, m.latestThumbnailUrl = buildJob(cached, state, isInPrint(rawState), m.taskDetail, m.taskListEntry, m.printStartTime, m.printed, m.localJobId)

	// A registration covers one run of one job (mirrors the moonraker monitor).
	if m.job == nil || m.job.Status != "in_progress" || m.job.JobId != m.registeredJobId {
		m.registeredJobId = ""
	}

	// Enforcement policy: pause/cancel a print that isn't authorized
	// (registeredJobId set and mismatched, and allowNoRegPrint is false).
	// Mirrors the moonraker monitor's equivalent policy so both backends
	// behave the same way for the controller/hub integration.
	printerShouldPrint := m.allowNoRegPrint || m.registeredJobId != ""
	progress := float32(cached.McPercent) / 100

	var wantCancel, wantPause, wantResume bool

	// Commands act on whatever the printer is doing now, so make sure that is
	// what we think it is before sending any. PrePrint is included so that the
	// report is there by the time printing starts.
	canAct := !m.needsRefresh
	mayAct := (isInPrint(rawState) && !printerShouldPrint) || (m.jobPausedByMonitor && printerShouldPrint)
	if !canAct && (mayAct || m.refreshWanted) && !m.sending && !now.Before(m.nextPushAllAt) {
		m.nextPushAllAt = now.Add(pushAllInterval)
		request = newPushAll()
	}

	if canAct && rawState == printer.Printing && !printerShouldPrint {
		m.logger.Infoln("Printer should not print now!!")

		// Pause once the unauthorized print has run long enough or gotten far
		// enough along (whichever threshold is configured) — jobPausedByMonitor
		// latches so the actual pause command (issued below, outside the lock)
		// keeps getting retried on every subsequent tick until it succeeds.
		if m.printed > m.config.NoPauseDuration ||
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
	if canAct && rawState == printer.Printing && !printerShouldPrint && m.jobPausedByMonitor {
		wantPause = true
	}

	// Once authorization is restored, undo our own pause. The latch is kept
	// until the printer has actually left Pause, so a failed resume is retried
	// and a pause that is still in flight gets undone when it lands. A print
	// that also has a real fault is not resumed until the fault is cleared.
	if canAct && m.jobPausedByMonitor && printerShouldPrint {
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

	if request != nil {
		m.sendInBackground(request)
	}

	m.mu.Unlock()

	// Cloud-only: kick off a task-detail/task-list fetch if the task id
	// changed. Cheap no-op for LAN mode and once cached for this task.
	m.maybeFetchTaskDetail(cached.TaskID)
	m.maybeFetchTaskList(cached.TaskID, !isInPrint(rawState))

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

// sendInBackground publishes a request without holding up evaluate(), which has
// to keep running to notice that the connection is stuck. Must be called with
// m.mu held and m.sending false.
func (m *Monitor) sendInBackground(request any) {
	m.sending = true
	go func() {
		err := m.transport.Publish(request)
		m.mu.Lock()
		m.sending = false
		m.mu.Unlock()
		if err != nil {
			m.logger.Warnf("bambu status request failed: %s", err)
		}
	}()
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

// trackJob notices when a different print starts and resets what we track per
// print. It also corrects cached.McPercent, which the printer leaves at the
// previous print's value until the new one makes progress.
//
// A print without cloud ids (Bambu reports both as "0") gets a local one. It is
// kept after the print ends, so the hub sees one job from start to finish,
// while printing the same file again yields a new id (and so needs a new
// registration). The report has nothing that identifies such a print, so if
// this process restarts mid-print the job gets a new id. That errs on the side
// of asking for registration again rather than authorizing the wrong print.
//
// resynced means that anything may have happened since the last call. Must be
// called with m.mu held.
func (m *Monitor) trackJob(cached *CachedPrint, resynced bool, now time.Time) {
	inPrint := isInPrint(mapState(cached.GcodeState))
	running := cached.GcodeState == "RUNNING" || cached.GcodeState == "PAUSE"

	key, hasCloudId := currentJobId(*cached)
	if !hasCloudId {
		// gcode_file is cleared when the print ends; subtask_name is not.
		if key = cached.SubtaskName; key == "" {
			key = cached.GcodeFile
		}
		if key == "" {
			key = m.jobKey
		}
	}
	isNew := key != m.jobKey || (inPrint && !m.wasInPrint) || (!hasCloudId && m.localJobId == "")

	switch {
	case inPrint && !running, inPrint && isNew && !resynced:
		m.stalePercent = cached.McPercent
	case resynced && isNew, !inPrint, cached.McPercent != m.stalePercent:
		m.stalePercent = -1
	}
	if m.stalePercent >= 0 {
		cached.McPercent = 0
	}

	// Progress never goes back within a print, so this is a reprint whose start
	// we missed.
	if resynced && inPrint && cached.McPercent < m.lastPercent {
		isNew = true
	}

	if isNew {
		m.jobKey = key
		m.printed = 0
		m.printingFrom = time.Time{}
		m.jobPausedByMonitor = false
		m.printStartTime = time.Time{} // unknown if it had ended before we saw it
		if inPrint {
			m.printStartTime = now
		}
		m.localJobId = ""
		if !hasCloudId {
			m.localJobId = hashJobId(m.serial, key, m.printStartTime)
		}
	}
	if !inPrint {
		m.jobPausedByMonitor = false
	}
	if resynced && running {
		// It has been printing while we weren't watching.
		if estimate := estimateElapsedFromProgress(*cached); estimate > m.printed {
			m.printed = estimate
			if isNew {
				m.printStartTime = now.Add(-estimate)
			}
		}
	}
	m.lastPercent = cached.McPercent
	m.wasInPrint = inPrint
}

// maybeFetchTaskDetail fetches richer task metadata from the Bambu cloud API,
// once per task. No-op in LAN mode (account is nil there).
func (m *Monitor) maybeFetchTaskDetail(taskId string) {
	if m.account == nil || taskId == "" || taskId == "0" {
		return
	}

	m.mu.Lock()
	ctx := m.ctx
	ok := ctx != nil && m.taskDetailFetch.begin(taskId, time.Now())
	m.mu.Unlock()
	if !ok {
		return
	}

	go func() {
		creds, _ := m.account.Current()
		detail, err := fetchTaskDetail(ctx, m.account.apiBase, creds.Token, taskId)

		m.mu.Lock()
		defer m.mu.Unlock()
		m.taskDetailFetch.finish(err == nil)
		if err != nil {
			m.logger.Warnf("bambu task detail fetch failed: %s", err)
			return
		}
		m.taskDetail = detail
	}()
}

// maybeFetchTaskList looks up the task's start time, and again its end time
// once the print has ended. The entry may show up late, hence the retries.
func (m *Monitor) maybeFetchTaskList(taskId string, ended bool) {
	if m.account == nil || taskId == "" || taskId == "0" {
		return
	}
	key := taskId
	if ended {
		key += "/ended"
	}

	m.mu.Lock()
	ctx := m.ctx
	ok := ctx != nil && m.taskListFetch.begin(key, time.Now())
	m.mu.Unlock()
	if !ok {
		return
	}

	go func() {
		creds, _ := m.account.Current()
		list, err := fetchTaskList(ctx, m.account.apiBase, creds.Token)

		m.mu.Lock()
		defer m.mu.Unlock()
		entry := matchingTaskListEntry(list, m.serial, taskId)
		m.taskListFetch.finish(entry != nil && (!ended || entry.EndTime != ""))
		if err != nil {
			m.logger.Warnf("bambu task list fetch failed: %s", err)
		}
		if entry != nil {
			m.taskListEntry = entry
		}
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

// estimateElapsedFromProgress back-derives an approximate elapsed print time
// from the firmware-reported remaining time and percent complete, assuming
// remaining time scales linearly with the remaining progress fraction
// (elapsed/remaining ≈ percent/(1-percent)). Used only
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
		if t, err := time.Parse(time.RFC3339, entry.StartTime); err == nil {
			job.StartTime = &t
		}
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

// hashJobId derives an id for a print without cloud ids. See trackJob.
func hashJobId(serial, name string, seenAt time.Time) string {
	sum := sha1.Sum([]byte(serial + "|" + name + "|" + strconv.FormatInt(seenAt.UnixNano(), 10)))
	return jobIdHashPrefix + hex.EncodeToString(sum[:8])
}
