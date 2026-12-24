package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"3dp-controller/internal/printer"

	"go.uber.org/zap"
)

type fakeTransport struct {
	sent []printCommand
	err  error
}

func (f *fakeTransport) SetHandlers(func(*ReportEnvelope, []byte), func(), func(error)) {}
func (f *fakeTransport) Connect(context.Context) error                                  { return nil }
func (f *fakeTransport) Close()                                                         {}
func (f *fakeTransport) Publish(p any) error {
	if c, ok := p.(commandPayload); ok {
		f.sent = append(f.sent, c.Print)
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

func newTestMonitor() (*Monitor, *fakeTransport) {
	tr := &fakeTransport{}
	return &Monitor{
		serial:    "SERIAL",
		logger:    zap.NewNop().Sugar(),
		transport: tr,
		config:    printer.MonitorConfig{NoPauseDuration: 5 * time.Minute},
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
	report(t, m, `{"command":"push_status","mc_percent":41}`)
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
	report(t, m, `{"command":"push_status","mc_percent":5}`)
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
	m.printStartTime = time.Now().Add(-6 * time.Minute)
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
