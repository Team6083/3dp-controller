package bambu

import (
	"fmt"
	"strings"
	"time"

	"3dp-controller/internal/printer"
)

const (
	cmdPause  = "pause"
	cmdResume = "resume"
	cmdStop   = "stop"

	// commandTimeout is how long a command may take to show up in the
	// printer's reported state before it counts as failed.
	commandTimeout = 30 * time.Second
	// commandRetryDelay is how long to wait before re-sending a command that
	// failed, so a printer that rejects us isn't hammered on every tick.
	commandRetryDelay = 30 * time.Second

	// firstSequenceID keeps our sequence ids clear of the ones other clients
	// on the same report topic use ("0", and Bambu Studio's 20000 range).
	firstSequenceID = 100000
)

// pendingCommand is a command that was sent but has not taken effect yet.
type pendingCommand struct {
	name     string
	seq      string
	sentAt   time.Time
	accepted bool // the printer replied with result=success
}

// commandTracker follows pause/resume/stop commands until the printer's
// reported state shows they took effect. A successful MQTT publish says
// nothing about that: the printer may reject the command (e.g. firmware
// authorization control) or never answer. All methods must be called with
// Monitor.mu held.
type commandTracker struct {
	seq     int
	pending *pendingCommand
	retryAt map[string]time.Time

	failedCommand string
	failure       string // human-readable, "" when there is none
}

// begin registers name as in flight and returns its sequence id. It returns
// false when the same command is already in flight or failed recently. A
// different command supersedes the one in flight.
func (t *commandTracker) begin(name string, now time.Time) (seq string, ok bool) {
	if t.isPending(name) || now.Before(t.retryAt[name]) {
		return "", false
	}

	t.seq++
	seq = fmt.Sprintf("%d", firstSequenceID+t.seq)
	t.pending = &pendingCommand{name: name, seq: seq, sentAt: now}
	return seq, true
}

func (t *commandTracker) isPending(name string) bool {
	return t.pending != nil && t.pending.name == name
}

// handleReply applies the printer's reply to the command in flight. Replies
// to other clients' commands are ignored. It reports whether our command was
// rejected.
func (t *commandTracker) handleReply(r *PrintReport, now time.Time) (rejected bool) {
	if t.pending == nil || r.Command == nil || r.SequenceID == nil || r.Result == nil ||
		*r.Command != t.pending.name || *r.SequenceID != t.pending.seq {
		return false
	}

	if strings.EqualFold(*r.Result, "success") {
		t.pending.accepted = true
		return false
	}

	reason := *r.Result
	if r.Reason != nil && *r.Reason != "" {
		reason = *r.Reason
	}
	t.fail(t.pending.seq, "rejected by printer: "+reason, now)
	return true
}

// fail marks the command with the given sequence id as failed. It is a no-op
// if that command is no longer the one in flight.
func (t *commandTracker) fail(seq, reason string, now time.Time) {
	if t.pending == nil || t.pending.seq != seq {
		return
	}

	name := t.pending.name
	t.pending = nil
	if t.retryAt == nil {
		t.retryAt = make(map[string]time.Time)
	}
	t.retryAt[name] = now.Add(commandRetryDelay)
	t.failedCommand = name
	t.failure = fmt.Sprintf("%s command failed: %s", name, reason)
}

// settle compares the printer's state with the outstanding command: it
// completes it once the state shows the effect, or fails it on timeout. It
// reports whether the command timed out.
func (t *commandTracker) settle(rawState printer.PrinterState, now time.Time) (timedOut bool) {
	if t.failure != "" && commandTookEffect(t.failedCommand, rawState) {
		t.clearFailure()
	}
	if t.pending == nil {
		return false
	}

	if commandTookEffect(t.pending.name, rawState) {
		delete(t.retryAt, t.pending.name)
		t.pending = nil
		t.clearFailure()
		return false
	}

	if now.Sub(t.pending.sentAt) < commandTimeout {
		return false
	}
	reason := "no reply from printer"
	if t.pending.accepted {
		reason = "accepted, but the printer state did not change"
	}
	t.fail(t.pending.seq, reason, now)
	return true
}

func (t *commandTracker) clearFailure() {
	t.failedCommand = ""
	t.failure = ""
}

// commandTookEffect reports whether rawState is what name aims for.
func commandTookEffect(name string, rawState printer.PrinterState) bool {
	switch name {
	case cmdPause:
		return rawState == printer.Pause || !isInPrint(rawState)
	case cmdResume:
		return rawState != printer.Pause
	case cmdStop:
		return !isInPrint(rawState)
	default:
		return true
	}
}

func isInPrint(rawState printer.PrinterState) bool {
	return rawState == printer.Printing || rawState == printer.PrePrint || rawState == printer.Pause
}
