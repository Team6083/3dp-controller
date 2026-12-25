package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"3dp-controller/internal/printer"

	"go.uber.org/zap"
)

type fakeTransport struct {
	mu       sync.Mutex
	block    chan struct{} // when set, probes hang until it is closed
	sent     []printCommand
	pushAlls int
	probes   int
	err      error
}

func (f *fakeTransport) SetHandlers(func(*ReportEnvelope, []byte), func(), func(error)) {}
func (f *fakeTransport) Connect(context.Context) error                                  { return nil }
func (f *fakeTransport) Close()                                                         {}
func (f *fakeTransport) Publish(p any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := p.(commandPayload); ok {
		f.sent = append(f.sent, c.Print)
	}
	if _, ok := p.(pushAllPayload); ok {
		f.pushAlls++
	}
	if _, ok := p.(getVersionPayload); ok {
		f.probes++
		if f.block != nil {
			f.mu.Unlock()
			<-f.block
			f.mu.Lock()
		}
	}
	return f.err
}

func (f *fakeTransport) commands() string {
	var names []string
	for _, c := range f.sent {
		names = append(names, c.Command)
	}
	return strings.Join(names, ",")
}

// newTestMonitor returns a monitor that treats its first report as a full one.
func newTestMonitor() (*Monitor, *fakeTransport) {
	tr := &fakeTransport{}
	return &Monitor{
		serial:    "SERIAL",
		logger:    zap.NewNop().Sugar(),
		transport: tr,
		config:    printer.MonitorConfig{NoPauseDuration: 5 * time.Minute},

		stalePercent:   -1,
		connected:      true,
		synced:         true,
		resynced:       true,
		lastReportTime: time.Now(),
		lastStatusTime: time.Now(),
	}, tr
}

// report feeds a "print" object through the same path as a real MQTT message
// and runs one evaluation tick.
func report(t *testing.T, m *Monitor, body string) {
	t.Helper()
	raw := []byte(`{"print":` + body + `}`)
	var env ReportEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	m.onReport(&env, raw)
	m.evaluate()
}

func reply(t *testing.T, m *Monitor, c printCommand, result, reason string) {
	t.Helper()
	report(t, m, fmt.Sprintf(`{"command":%q,"sequence_id":%q,"param":"","result":%q,"reason":%q}`,
		c.Command, c.SequenceID, result, reason))
}

func wantCommands(t *testing.T, tr *fakeTransport, want string) {
	t.Helper()
	if got := tr.commands(); got != want {
		t.Fatalf("sent commands = %q, want %q", got, want)
	}
}

const runningLong = `{"command":"push_status","gcode_state":"RUNNING","task_id":"1","mc_percent":50,"mc_remaining_time":60,"layer_num":3}`

func TestLocalPrintGetsStableJobId(t *testing.T) {
	m, _ := newTestMonitor()
	m.allowNoRegPrint = true

	const start = `{"command":"push_status","gcode_state":"PREPARE","task_id":"0","subtask_id":"0","subtask_name":"part.gcode.3mf","gcode_file":"part.3mf","mc_percent":100}`
	report(t, m, start)
	first := m.Job().JobId
	if !strings.HasPrefix(first, jobIdHashPrefix) {
		t.Fatalf("JobId = %q, want a %s id", first, jobIdHashPrefix)
	}

	m.SetRegisteredJobId(first)
	report(t, m, `{"command":"push_status","gcode_state":"RUNNING","mc_percent":0}`)
	report(t, m, `{"command":"push_status","mc_percent":40,"layer_num":9}`)

	// A connection drop must not change the job's identity.
	m.onDisconnect(nil)
	m.evaluate()
	m.onConnect()
	report(t, m, `{"command":"push_status","msg":0,"gcode_state":"RUNNING","task_id":"0","subtask_id":"0","subtask_name":"part.gcode.3mf","gcode_file":"part.3mf","mc_percent":41,"print_error":0}`)
	if got := m.Job().JobId; got != first {
		t.Errorf("JobId changed mid-print: %q -> %q", first, got)
	}
	if got := m.RegisteredJobId(); got != first {
		t.Errorf("registration lost: %q", got)
	}

	// The printer clears gcode_file when the print ends.
	report(t, m, `{"command":"push_status","gcode_state":"FINISH","gcode_file":"","mc_percent":100}`)
	if got := m.Job(); got.JobId != first || got.Status != "completed" {
		t.Errorf("finished job = %q/%q, want %q/completed", got.JobId, got.Status, first)
	}

	// Printing the same file again is a different job.
	report(t, m, start)
	second := m.Job().JobId
	if second == first {
		t.Error("reprint reused the previous JobId")
	}
	if got := m.RegisteredJobId(); got != "" {
		t.Errorf("reprint kept registration %q", got)
	}

	// Also when its start was missed.
	report(t, m, `{"command":"push_status","gcode_state":"RUNNING","mc_percent":60}`)
	m.onConnect()
	report(t, m, `{"command":"push_status","msg":0,"gcode_state":"RUNNING","task_id":"0","subtask_id":"0","subtask_name":"part.gcode.3mf","gcode_file":"part.3mf","mc_percent":5,"print_error":0}`)
	if got := m.Job().JobId; got == second {
		t.Error("reprint after missed start reused the previous JobId")
	}
}

func TestCommandReplyIsNotMergedIntoState(t *testing.T) {
	m, _ := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"FINISH","task_id":"1"}`)
	report(t, m, `{"command":"project_file","task_id":"2","sequence_id":"0","result":"success"}`)
	if got := m.Job().JobId; got != "task:1" {
		t.Errorf("JobId = %q, want task:1", got)
	}
}

func TestPauseAndResumeUnauthorizedPrint(t *testing.T) {
	m, tr := newTestMonitor()

	report(t, m, runningLong)
	wantCommands(t, tr, "pause")

	// In flight, then accepted: not sent again.
	m.evaluate()
	reply(t, m, tr.sent[0], "success", "success")
	wantCommands(t, tr, "pause")

	// An ordinary pause sets print_error; it isn't a fault.
	report(t, m, fmt.Sprintf(`{"command":"push_status","gcode_state":"PAUSE","print_error":%d}`, printErrorPausedByUser))
	if m.State() != printer.Pause || m.ErrorDetail() != nil || m.Message() != "" {
		t.Errorf("state=%v detail=%v message=%q, want a plain pause", m.State(), m.ErrorDetail(), m.Message())
	}

	m.SetAllowNoRegPrint(true)
	m.evaluate()
	wantCommands(t, tr, "pause,resume")
	if !m.JobPausedByMonitor() {
		t.Error("latch dropped before the printer resumed")
	}

	report(t, m, `{"command":"push_status","gcode_state":"RUNNING","print_error":0}`)
	if m.JobPausedByMonitor() || m.State() != printer.Printing {
		t.Errorf("latch=%v state=%v after resume", m.JobPausedByMonitor(), m.State())
	}
	wantCommands(t, tr, "pause,resume")
}

func TestAuthorizedWhilePauseInFlight(t *testing.T) {
	m, tr := newTestMonitor()
	report(t, m, runningLong)
	m.SetAllowNoRegPrint(true)
	m.evaluate() // still RUNNING
	report(t, m, `{"command":"push_status","gcode_state":"PAUSE"}`)
	wantCommands(t, tr, "pause,resume")
}

func TestNoResumeWhileFaulted(t *testing.T) {
	m, tr := newTestMonitor()
	report(t, m, runningLong)
	report(t, m, `{"command":"push_status","gcode_state":"PAUSE","print_error":134184966}`)
	m.SetAllowNoRegPrint(true)
	m.evaluate()
	wantCommands(t, tr, "pause")

	report(t, m, `{"command":"push_status","print_error":0}`)
	wantCommands(t, tr, "pause,resume")
}

func TestFaultDoesNotBypassEnforcement(t *testing.T) {
	m, tr := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"RUNNING","task_id":"1","mc_percent":1,"layer_num":1,"print_error":134184966}`)
	if m.State() != printer.Error {
		t.Fatalf("state = %v, want Error", m.State())
	}
	wantCommands(t, tr, "")

	// The clock must keep running, or NoPauseDuration would never be reached.
	m.printingFrom = time.Now().Add(-6 * time.Minute)
	m.evaluate()
	wantCommands(t, tr, "pause")
}

func TestRejectedCommandIsReportedAndRetried(t *testing.T) {
	m, tr := newTestMonitor()
	report(t, m, runningLong)

	// Another client's reply must not be mistaken for ours.
	reply(t, m, printCommand{Command: "pause", SequenceID: "0"}, "failed", "other")
	if m.Message() != "" {
		t.Fatalf("Message = %q, want none", m.Message())
	}

	reply(t, m, tr.sent[0], "failed", "verify failed")
	if !strings.Contains(m.Message(), "verify failed") {
		t.Errorf("Message = %q, want the rejection reason", m.Message())
	}
	m.evaluate()
	wantCommands(t, tr, "pause") // backing off

	m.commands.retryAt[cmdPause] = time.Now()
	m.evaluate()
	wantCommands(t, tr, "pause,pause")

	report(t, m, `{"command":"push_status","gcode_state":"PAUSE"}`)
	if m.Message() != "" {
		t.Errorf("Message = %q, want cleared", m.Message())
	}
}

func TestCommandWithoutEffectTimesOut(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		m, tr := newTestMonitor()
		report(t, m, runningLong)
		want := "no reply"
		if accepted {
			reply(t, m, tr.sent[0], "success", "success")
			want = "did not change"
		}
		m.commands.pending.sentAt = time.Now().Add(-commandTimeout)
		m.evaluate()
		if !strings.Contains(m.Message(), want) {
			t.Errorf("Message = %q, want it to contain %q", m.Message(), want)
		}
	}
}

func TestPublishErrorIsReported(t *testing.T) {
	m, tr := newTestMonitor()
	tr.err = errors.New("not connected")
	report(t, m, runningLong)
	if !strings.Contains(m.Message(), "not connected") {
		t.Errorf("Message = %q", m.Message())
	}
}

func TestCancelFallsBackToPause(t *testing.T) {
	m, tr := newTestMonitor()
	m.config.ShouldCancelProgress = 0.1
	report(t, m, runningLong)
	wantCommands(t, tr, "stop")

	reply(t, m, tr.sent[0], "failed", "no")
	wantCommands(t, tr, "stop,pause")
}

func TestStaleStateIsNotActedOn(t *testing.T) {
	const full = `{"command":"push_status","msg":0,"gcode_state":%q,"task_id":"1","mc_percent":60,"mc_remaining_time":60,"layer_num":3,"print_error":%d}`

	// Idle, then the printer drops off while we stay connected to the broker.
	m, tr := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"IDLE","task_id":"0"}`)
	m.lastReportTime = time.Now().Add(-time.Hour)
	report(t, m, `{"command":"push_status","msg":1,"mc_percent":60}`)
	if m.State() != printer.Disconnected || tr.pushAlls != 1 {
		t.Fatalf("state = %v, pushalls = %d; want disconnected and a new full report requested", m.State(), tr.pushAlls)
	}
	m.evaluate()
	if tr.pushAlls != 1 {
		t.Error("requested full reports back to back")
	}
	m.nextPushAllAt = time.Now()
	m.evaluate()
	if tr.pushAlls != 2 {
		t.Error("a lost request was not retried")
	}
	report(t, m, fmt.Sprintf(full, "RUNNING", 0))
	wantCommands(t, tr, "pause")

	// Paused by us, then a fault is raised during a gap.
	report(t, m, `{"command":"push_status","gcode_state":"PAUSE"}`)
	m.lastReportTime = time.Now().Add(-time.Hour)
	m.SetAllowNoRegPrint(true)
	report(t, m, `{"command":"push_status","msg":1,"bed_temper":60}`)
	report(t, m, fmt.Sprintf(full, "PAUSE", 134184966))
	wantCommands(t, tr, "pause")
	report(t, m, `{"command":"push_status","msg":1,"print_error":0}`)
	wantCommands(t, tr, "pause,resume")
}

func TestOtherMessagesDoNotCountAsReports(t *testing.T) {
	m, _ := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"IDLE"}`)
	last := m.lastReportTime
	report(t, m, `{"command":"pause","sequence_id":"0","result":"success"}`)
	m.onReport(&ReportEnvelope{}, []byte(`{"info":{}}`))
	if m.lastReportTime != last {
		t.Error("lastReportTime moved without a status report")
	}
}

func versionReply(t *testing.T, m *Monitor) {
	t.Helper()
	raw := []byte(`{"info":{"command":"get_version","sequence_id":"0"}}`)
	var env ReportEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	m.onReport(&env, raw)
	m.evaluate()
}

// waitSent waits for requests that are sent in the background.
func waitSent(t *testing.T, m *Monitor) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		m.mu.RLock()
		sending := m.sending
		m.mu.RUnlock()
		if !sending {
			return
		}
	}
	t.Fatal("background request never finished")
}

const fullStatus = `{"command":"push_status","msg":0,"gcode_state":%q,"task_id":%q,"mc_percent":%d,"mc_remaining_time":60,"layer_num":3,"print_error":0}`

func TestVersionReplyDoesNotRefreshPrintState(t *testing.T) {
	m, tr := newTestMonitor()
	m.config.ShouldCancelProgress = 0.1
	m.allowNoRegPrint = true
	report(t, m, runningLong)

	// Only version replies for longer than staleThreshold.
	m.lastStatusTime = time.Now().Add(-staleThreshold - 2*time.Second)
	versionReply(t, m)
	printed := m.printed
	m.SetAllowNoRegPrint(false)
	m.evaluate()
	waitSent(t, m)
	wantCommands(t, tr, "")
	if m.State() != printer.Printing || tr.pushAlls != 1 {
		t.Fatalf("state = %v, pushalls = %d; want printing and a full report requested", m.State(), tr.pushAlls)
	}
	if m.printed != printed {
		t.Error("counted print time without a recent status")
	}

	// A delta doesn't make up for what may have been missed.
	report(t, m, `{"command":"push_status","msg":1,"bed_temper":60}`)
	waitSent(t, m)
	wantCommands(t, tr, "")
	if tr.pushAlls != 1 {
		t.Error("requested full reports back to back")
	}

	// It turns out to be printing something else, which has only just started.
	report(t, m, fmt.Sprintf(fullStatus, "RUNNING", "2", 5))
	wantCommands(t, tr, "")
	if got := m.Job().JobId; got != "task:2" {
		t.Errorf("JobId = %q, want task:2", got)
	}
	report(t, m, `{"command":"push_status","msg":1,"mc_percent":20}`)
	wantCommands(t, tr, "stop")
}

func TestLostPrintStartIsNoticed(t *testing.T) {
	for _, allow := range []bool{false, true} {
		m, tr := newTestMonitor()
		m.config.ShouldCancelProgress = 0.1
		m.allowNoRegPrint = allow
		report(t, m, `{"command":"push_status","msg":0,"gcode_state":"IDLE","task_id":"0","mc_percent":0,"layer_num":0,"print_error":0}`)
		m.lastStatusTime = time.Now().Add(-staleThreshold - 2*time.Second)
		versionReply(t, m)

		// An idle printer isn't asked for full reports over and over.
		report(t, m, `{"command":"push_status","msg":1,"bed_temper":25}`)
		waitSent(t, m)
		if tr.pushAlls != 0 {
			t.Fatalf("pushalls = %d while idle, want 0", tr.pushAlls)
		}

		// The report that it started printing was lost; only progress arrives.
		report(t, m, `{"command":"push_status","msg":1,"mc_percent":20,"layer_num":5}`)
		waitSent(t, m)
		report(t, m, `{"command":"push_status","msg":1,"mc_percent":21}`)
		waitSent(t, m)
		if tr.pushAlls != 1 {
			t.Fatalf("pushalls = %d, want 1", tr.pushAlls)
		}

		// The request itself may be lost too.
		m.nextPushAllAt = time.Now()
		m.evaluate()
		waitSent(t, m)
		if tr.pushAlls != 2 {
			t.Fatalf("pushalls = %d, want a retry", tr.pushAlls)
		}

		report(t, m, fmt.Sprintf(fullStatus, "RUNNING", "2", 21))
		if m.State() != printer.Printing {
			t.Errorf("state = %v, want printing", m.State())
		}
		want := "stop"
		if allow {
			want = ""
		}
		wantCommands(t, tr, want)

		m.nextPushAllAt = time.Now()
		m.evaluate()
		waitSent(t, m)
		if tr.pushAlls != 2 {
			t.Error("still requesting full reports after getting one")
		}
	}
}

func TestRefreshKeepsIgnoringLeftoverProgress(t *testing.T) {
	m, tr := newTestMonitor()
	m.config.ShouldCancelProgress = 0.1
	report(t, m, `{"command":"push_status","gcode_state":"FINISH","task_id":"1","mc_percent":100,"layer_num":3}`)
	m.lastStatusTime = time.Now().Add(-time.Minute)
	versionReply(t, m)

	// The new print still reports the previous one's 100%.
	report(t, m, `{"command":"push_status","msg":1,"gcode_state":"RUNNING","task_id":"2"}`)
	waitSent(t, m)
	if tr.pushAlls != 1 {
		t.Fatalf("pushalls = %d, want 1", tr.pushAlls)
	}
	report(t, m, fmt.Sprintf(fullStatus, "RUNNING", "2", 100))
	wantCommands(t, tr, "")
}

func TestStuckProbeDoesNotBlockEvaluate(t *testing.T) {
	m, tr := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"FINISH","task_id":"1"}`)
	tr.block = make(chan struct{})

	done := make(chan struct{})
	go func() {
		defer close(done)
		m.lastReportTime = time.Now().Add(-20 * time.Second)
		m.evaluate()
		m.nextProbeAt = time.Now()
		m.evaluate() // must not start a second one
		m.lastReportTime = time.Now().Add(-staleThreshold - time.Second)
		m.evaluate()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("evaluate is stuck behind the probe")
	}
	if m.State() != printer.Disconnected {
		t.Errorf("state = %v, want disconnected", m.State())
	}
	close(tr.block)
	waitSent(t, m)
	if tr.probes != 1 {
		t.Errorf("probes = %d, want 1", tr.probes)
	}
}

func TestQuietPrinterIsProbed(t *testing.T) {
	quietFor := func(m *Monitor, d time.Duration) {
		m.lastReportTime = time.Now().Add(-d)
		m.evaluate()
		waitSent(t, m)
	}

	m, tr := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"FINISH","task_id":"1"}`)
	if tr.probes != 0 {
		t.Fatal("probed a printer that is reporting")
	}

	// It answers, so it stays connected without a new full report.
	quietFor(m, 20*time.Second)
	m.evaluate()
	if tr.probes != 1 {
		t.Fatalf("probes = %d, want 1", tr.probes)
	}
	versionReply(t, m)
	if time.Since(m.lastReportTime) > time.Second || m.State() != printer.Ready || tr.pushAlls != 0 {
		t.Fatalf("state = %v, pushalls = %d; want ready and none", m.State(), tr.pushAlls)
	}

	// A lost probe is retried.
	m.nextProbeAt = time.Now()
	quietFor(m, 25*time.Second)
	if tr.probes != 2 {
		t.Fatalf("probes = %d, want 2", tr.probes)
	}

	// It doesn't answer in time. A late answer doesn't make the old state valid.
	quietFor(m, staleThreshold+time.Second)
	if m.State() != printer.Disconnected {
		t.Fatalf("state = %v, want disconnected", m.State())
	}
	versionReply(t, m)
	if m.State() != printer.Disconnected {
		t.Errorf("state = %v after a late reply, want disconnected until a full report", m.State())
	}
}

func TestNewPrintDoesNotInheritProgress(t *testing.T) {
	m, tr := newTestMonitor()
	m.config.ShouldCancelProgress = 0.1
	m.allowNoRegPrint = true
	report(t, m, runningLong)
	report(t, m, `{"command":"push_status","gcode_state":"FAILED"}`)
	m.allowNoRegPrint = false

	report(t, m, `{"command":"push_status","gcode_state":"PREPARE","task_id":"2"}`)
	report(t, m, `{"command":"push_status","gcode_state":"RUNNING"}`)
	if m.printed != 0 {
		t.Errorf("printed = %v, want 0", m.printed)
	}
	wantCommands(t, tr, "") // still in its grace period

	report(t, m, `{"command":"push_status","mc_percent":0}`)
	report(t, m, `{"command":"push_status","mc_percent":11}`)
	wantCommands(t, tr, "stop")
}

func TestLocalJobIdSurvivesLateProgressReset(t *testing.T) {
	m, _ := newTestMonitor()
	report(t, m, `{"command":"push_status","gcode_state":"FINISH","task_id":"0","subtask_name":"a","mc_percent":100}`)
	report(t, m, `{"command":"push_status","gcode_state":"PREPARE"}`)
	id := m.Job().JobId
	m.SetRegisteredJobId(id)
	report(t, m, `{"command":"push_status","gcode_state":"RUNNING"}`)
	report(t, m, `{"command":"push_status","mc_percent":0}`)
	report(t, m, `{"command":"push_status","mc_percent":1}`)
	if m.Job().JobId != id || m.RegisteredJobId() != id {
		t.Errorf("job = %q, registered = %q, want %q", m.Job().JobId, m.RegisteredJobId(), id)
	}
}

func TestPauseLatchEndsWithTheJob(t *testing.T) {
	m, tr := newTestMonitor()
	report(t, m, runningLong)
	report(t, m, `{"command":"push_status","gcode_state":"PAUSE"}`)
	report(t, m, `{"command":"push_status","gcode_state":"FAILED"}`)
	report(t, m, `{"command":"push_status","gcode_state":"PREPARE","task_id":"2","mc_percent":0}`)
	report(t, m, `{"command":"push_status","gcode_state":"RUNNING","mc_percent":1}`)
	wantCommands(t, tr, "pause") // the new print gets its own grace period

	// Somebody else paused it, so it isn't ours to resume.
	report(t, m, `{"command":"push_status","gcode_state":"PAUSE"}`)
	m.SetAllowNoRegPrint(true)
	m.evaluate()
	wantCommands(t, tr, "pause")
}

func TestGracePeriodCountsOnlyPrinting(t *testing.T) {
	m, tr := newTestMonitor()
	tick := func(body string) {
		t.Helper()
		report(t, m, body)
		if !m.printingFrom.IsZero() {
			m.printingFrom = m.printingFrom.Add(-4 * time.Minute)
		}
	}
	tick(`{"command":"push_status","gcode_state":"PREPARE","task_id":"1","mc_percent":0}`)
	m.printStartTime = time.Now().Add(-time.Hour)
	tick(`{"command":"push_status","gcode_state":"RUNNING","mc_percent":1}`)
	tick(`{"command":"push_status","mc_percent":2}`) // 4 min
	wantCommands(t, tr, "")
	tick(`{"command":"push_status","mc_percent":3}`) // 8 min
	wantCommands(t, tr, "pause")
}

func TestRegistrationEndsWithTheJob(t *testing.T) {
	m, _ := newTestMonitor()
	m.SetRegisteredJobId("task:1")
	report(t, m, runningLong)
	if m.RegisteredJobId() != "task:1" {
		t.Fatal("registration lost while printing")
	}
	report(t, m, `{"command":"push_status","gcode_state":"FINISH"}`)
	if got := m.RegisteredJobId(); got != "" {
		t.Errorf("registration %q outlived the job", got)
	}
}

func TestFetchStateRetries(t *testing.T) {
	var s fetchState
	now := time.Now()
	for i := range fetchMaxAttempts {
		if !s.begin("1", now) || s.begin("1", now) {
			t.Fatalf("attempt %d: want exactly one fetch", i)
		}
		s.finish(false)
		if s.begin("1", now) {
			t.Fatal("retried without a delay")
		}
		now = now.Add(fetchRetryDelay)
	}
	if s.begin("1", now) {
		t.Error("never gives up")
	}
	if !s.begin("1/ended", now) {
		t.Error("a new key must start over")
	}
	s.finish(true)
	if s.begin("1/ended", now.Add(time.Hour)) {
		t.Error("fetched again after completing")
	}
}
