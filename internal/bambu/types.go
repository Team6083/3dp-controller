package bambu

// This file defines the Bambu Lab MQTT report and command payloads.
//
// A Bambu printer sends a FULL status report only when asked (a "pushall"),
// then sends DELTA reports that contain ONLY the fields that changed. To merge
// deltas without zero-value clobbering, PrintReport uses pointer fields: a nil
// pointer means "this field was absent from this message". CachedPrint holds
// the authoritative merged view.

// ReportEnvelope is the top-level report message on device/<serial>/report.
type ReportEnvelope struct {
	Print *PrintReport `json:"print,omitempty"`
	Info  *InfoReport  `json:"info,omitempty"`
}

// InfoReport is the "info" object of a message, e.g. the reply to get_version.
type InfoReport struct {
	Command string `json:"command"`
}

// PrintReport is the "print" object of a report. Pointer fields distinguish
// "absent" (nil) from a real zero value so deltas merge correctly.
type PrintReport struct {
	Command         *string  `json:"command,omitempty"` // echo of command, e.g. "push_status", "pause"
	Msg             *int     `json:"msg,omitempty"`     // 0 = full report, 1 = delta
	SequenceID      *string  `json:"sequence_id,omitempty"`
	Result          *string  `json:"result,omitempty"`      // only on command replies
	Reason          *string  `json:"reason,omitempty"`      // only on command replies
	GcodeState      *string  `json:"gcode_state,omitempty"` // IDLE|PREPARE|RUNNING|PAUSE|FINISH|FAILED|SLICING
	McPercent       *int     `json:"mc_percent,omitempty"`  // 0..100 print progress
	McRemainingTime *int     `json:"mc_remaining_time,omitempty"`
	GcodeFile       *string  `json:"gcode_file,omitempty"`
	SubtaskName     *string  `json:"subtask_name,omitempty"`
	SubtaskID       *string  `json:"subtask_id,omitempty"`
	TaskID          *string  `json:"task_id,omitempty"`
	LayerNum        *int     `json:"layer_num,omitempty"`
	TotalLayerNum   *int     `json:"total_layer_num,omitempty"`
	NozzleTemper    *float64 `json:"nozzle_temper,omitempty"`
	NozzleTarget    *float64 `json:"nozzle_target_temper,omitempty"`
	BedTemper       *float64 `json:"bed_temper,omitempty"`
	BedTarget       *float64 `json:"bed_target_temper,omitempty"`
	ChamberTemper   *float64 `json:"chamber_temper,omitempty"`
	PrintError      *int     `json:"print_error,omitempty"` // 0 = none; nonzero = HMS/print error code
}

// printChanged reports whether c differs from before in what is being printed or
// how far along it is, as opposed to e.g. temperatures, which also change while
// idle.
func (c *CachedPrint) printChanged(before CachedPrint) bool {
	return c.GcodeState != before.GcodeState ||
		c.McPercent != before.McPercent ||
		c.McRemainingTime != before.McRemainingTime ||
		c.LayerNum != before.LayerNum ||
		c.TotalLayerNum != before.TotalLayerNum ||
		c.TaskID != before.TaskID ||
		c.SubtaskID != before.SubtaskID ||
		c.SubtaskName != before.SubtaskName ||
		c.GcodeFile != before.GcodeFile ||
		c.PrintError != before.PrintError
}

// isFull reports whether p has the whole state rather than only what changed.
func (p *PrintReport) isFull() bool {
	return (p.Msg == nil || *p.Msg == 0) &&
		p.GcodeState != nil && p.McPercent != nil && p.PrintError != nil && p.TaskID != nil
}

// CachedPrint is the authoritative merged current view of the printer.
type CachedPrint struct {
	GcodeState      string  `json:"gcode_state"`
	McPercent       int     `json:"mc_percent"`
	McRemainingTime int     `json:"mc_remaining_time"` // minutes
	GcodeFile       string  `json:"gcode_file"`
	SubtaskName     string  `json:"subtask_name"`
	SubtaskID       string  `json:"subtask_id"`
	TaskID          string  `json:"task_id"`
	LayerNum        int     `json:"layer_num"`
	TotalLayerNum   int     `json:"total_layer_num"`
	NozzleTemper    float64 `json:"nozzle_temper"`
	NozzleTarget    float64 `json:"nozzle_target_temper"`
	BedTemper       float64 `json:"bed_temper"`
	BedTarget       float64 `json:"bed_target_temper"`
	ChamberTemper   float64 `json:"chamber_temper"`
	PrintError      int     `json:"print_error"`
}

// merge overlays the non-nil fields of a (possibly partial) report onto the
// cached state.
func (c *CachedPrint) merge(p *PrintReport) {
	if p == nil {
		return
	}
	if p.GcodeState != nil {
		c.GcodeState = *p.GcodeState
	}
	if p.McPercent != nil {
		c.McPercent = *p.McPercent
	}
	if p.McRemainingTime != nil {
		c.McRemainingTime = *p.McRemainingTime
	}
	if p.GcodeFile != nil {
		c.GcodeFile = *p.GcodeFile
	}
	if p.SubtaskName != nil {
		c.SubtaskName = *p.SubtaskName
	}
	if p.SubtaskID != nil {
		c.SubtaskID = *p.SubtaskID
	}
	if p.TaskID != nil {
		c.TaskID = *p.TaskID
	}
	if p.LayerNum != nil {
		c.LayerNum = *p.LayerNum
	}
	if p.TotalLayerNum != nil {
		c.TotalLayerNum = *p.TotalLayerNum
	}
	if p.NozzleTemper != nil {
		c.NozzleTemper = *p.NozzleTemper
	}
	if p.NozzleTarget != nil {
		c.NozzleTarget = *p.NozzleTarget
	}
	if p.BedTemper != nil {
		c.BedTemper = *p.BedTemper
	}
	if p.BedTarget != nil {
		c.BedTarget = *p.BedTarget
	}
	if p.ChamberTemper != nil {
		c.ChamberTemper = *p.ChamberTemper
	}
	if p.PrintError != nil {
		c.PrintError = *p.PrintError
	}
}

// ---------------------------
// Command payloads (published to device/<serial>/request)

type printCommand struct {
	SequenceID string `json:"sequence_id"`
	Command    string `json:"command"`
}

type commandPayload struct {
	Print printCommand `json:"print"`
}

type pushing struct {
	SequenceID string `json:"sequence_id"`
	Command    string `json:"command"`
}

type pushAllPayload struct {
	Pushing pushing `json:"pushing"`
}

// newCommand builds a pause/resume/stop command payload.
func newCommand(seq, command string) commandPayload {
	return commandPayload{Print: printCommand{SequenceID: seq, Command: command}}
}

// getVersionPayload asks for the firmware versions.
type getVersionPayload struct {
	Info infoRequest `json:"info"`
}

type infoRequest struct {
	SequenceID string `json:"sequence_id"`
	Command    string `json:"command"`
}

// newGetVersion builds the request used to check that a quiet printer is still
// there: it is much cheaper for the printer than a pushall.
func newGetVersion() getVersionPayload {
	return getVersionPayload{Info: infoRequest{SequenceID: "0", Command: "get_version"}}
}

// newPushAll builds the pushall request that asks for a full status report.
func newPushAll() pushAllPayload {
	return pushAllPayload{Pushing: pushing{SequenceID: "0", Command: "pushall"}}
}
