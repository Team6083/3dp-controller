package bambu

import (
	"3dp-controller/internal/printer"
	"encoding/json"
	"testing"
	"time"
)

func strp(s string) *string { return &s }
func intp(i int) *int       { return &i }

func TestRawReportMergesAcrossDeltas(t *testing.T) {
	var _ printer.RawReporter = (*Monitor)(nil)

	m := &Monitor{}

	// First message: a subset of fields, plus a nested object.
	m.mergeRawReport([]byte(`{
		"print": {
			"gcode_state": "RUNNING",
			"mc_percent": 42,
			"ams": {"version": 1}
		}
	}`))

	// Second message (delta): only mc_percent changes; other keys must survive.
	m.mergeRawReport([]byte(`{
		"print": {
			"mc_percent": 55
		}
	}`))

	report, ok := m.RawReport().(map[string]json.RawMessage)
	if !ok {
		t.Fatalf("RawReport() did not return a map, got %T", m.RawReport())
	}

	if string(report["mc_percent"]) != "55" {
		t.Errorf("mc_percent = %s, want 55 (delta should overwrite)", report["mc_percent"])
	}
	if string(report["gcode_state"]) != `"RUNNING"` {
		t.Errorf("gcode_state = %s, want to survive the delta merge", report["gcode_state"])
	}
	if _, ok := report["ams"]; !ok {
		t.Errorf("ams key dropped by delta merge")
	}
}

func TestCachedPrintMerge(t *testing.T) {
	var c CachedPrint

	// A full report seeds the cache.
	c.merge(&PrintReport{
		GcodeState:      strp("RUNNING"),
		McPercent:       intp(42),
		McRemainingTime: intp(13),
		GcodeFile:       strp("benchy.gcode.3mf"),
		SubtaskName:     strp("Benchy"),
		LayerNum:        intp(7),
	})

	if c.GcodeState != "RUNNING" || c.McPercent != 42 || c.GcodeFile != "benchy.gcode.3mf" ||
		c.SubtaskName != "Benchy" || c.LayerNum != 7 || c.McRemainingTime != 13 {
		t.Fatalf("unexpected cache after full report: %+v", c)
	}

	// A delta carrying only mc_percent must NOT clobber the other fields with
	// their zero values.
	c.merge(&PrintReport{McPercent: intp(50)})

	if c.McPercent != 50 {
		t.Errorf("McPercent not updated: got %d, want 50", c.McPercent)
	}
	if c.GcodeState != "RUNNING" {
		t.Errorf("GcodeState clobbered by delta: got %q, want RUNNING", c.GcodeState)
	}
	if c.GcodeFile != "benchy.gcode.3mf" {
		t.Errorf("GcodeFile clobbered by delta: got %q", c.GcodeFile)
	}
	if c.LayerNum != 7 {
		t.Errorf("LayerNum clobbered by delta: got %d, want 7", c.LayerNum)
	}

	// A genuine zero value can still be set explicitly.
	c.merge(&PrintReport{McPercent: intp(0)})
	if c.McPercent != 0 {
		t.Errorf("explicit zero not applied: got %d, want 0", c.McPercent)
	}

	// A nil report is a no-op.
	c.merge(nil)
	if c.GcodeState != "RUNNING" {
		t.Errorf("nil merge mutated cache")
	}
}

func TestBuildLatestJobTaskDetailEnrichment(t *testing.T) {
	detail := &TaskDetail{
		JobId: 12345,
		Name:  "Benchy v2",
		Context: TaskDetailContext{
			Plates: []TaskDetailPlate{
				{
					Weight:     12.5,
					Prediction: 3600,
					Thumbnail:  TaskDetailPicture{Url: "https://example.com/cover.png"},
				},
			},
		},
	}
	listEntry := &TaskListEntry{
		Id:      12345,
		EndTime: "2024-01-01T01:00:00Z",
	}

	cached := CachedPrint{
		GcodeState: "RUNNING",
		TaskID:     "12345",
		GcodeFile:  "benchy.gcode.3mf",
	}

	job, thumbURL := buildJob(cached, printer.Printing, false, detail, listEntry, time.Time{}, 0, "")
	if job == nil {
		t.Fatal("expected a job")
	}
	if job.Name != "Benchy v2" {
		t.Errorf("Name = %q, want enriched title", job.Name)
	}
	if job.EndTime == nil || job.EndTime.IsZero() {
		t.Errorf("EndTime not populated from task detail")
	}
	if !job.HasThumbnail {
		t.Errorf("expected HasThumbnail to be true")
	}
	if thumbURL != "https://example.com/cover.png" {
		t.Errorf("thumbnailUrl = %q, want the plate cover URL", thumbURL)
	}

	// A mismatched task id must not apply the cached detail.
	cached.TaskID = "99999"
	job, thumbURL = buildJob(cached, printer.Printing, false, detail, listEntry, time.Time{}, 0, "")
	if job.Name == "Benchy v2" {
		t.Errorf("stale task detail applied despite mismatched task id")
	}
	if job.HasThumbnail {
		t.Errorf("stale thumbnail entry applied despite mismatched task id")
	}
	if thumbURL != "" {
		t.Errorf("stale thumbnailUrl not cleared for mismatched task id")
	}
	if job.EndTime != nil {
		t.Errorf("EndTime = %v, want nil for mismatched task id", *job.EndTime)
	}
}

func TestRebaselinePausedDuration(t *testing.T) {
	// True start was 60 minutes ago (e.g. just corrected from Bambu Cloud),
	// but firmware currently reports 50% done with 20 minutes remaining ->
	// estimateElapsedFromProgress says only ~20 minutes of that has actually
	// been spent printing. The other ~40 minutes must have been paused.
	m := &Monitor{
		printStartTime: time.Now().Add(-60 * time.Minute),
		hasPrintStart:  true,
	}
	cached := CachedPrint{McPercent: 50, McRemainingTime: 20}

	m.pausedDuration = rebaselinePausedDuration(m.printStartTime, cached)

	wantPaused := 40 * time.Minute
	if diff := m.pausedDuration - wantPaused; diff < -time.Second || diff > time.Second {
		t.Errorf("pausedDuration = %v, want ~%v", m.pausedDuration, wantPaused)
	}

	wantElapsed := 20 * time.Minute
	elapsed := printElapsed(m.hasPrintStart, m.printStartTime, m.pausedDuration, m.isPaused, m.pauseStartedAt)
	if elapsed < wantElapsed-time.Second || elapsed > wantElapsed+time.Second {
		t.Errorf("printElapsed() = %v, want ~%v", elapsed, wantElapsed)
	}
}

func TestMapState(t *testing.T) {
	cases := map[string]printer.PrinterState{
		"IDLE":    printer.Ready,
		"FINISH":  printer.Ready,
		"PREPARE": printer.PrePrint,
		"SLICING": printer.PrePrint,
		"RUNNING": printer.Printing,
		"PAUSE":   printer.Pause,
		"FAILED":  printer.Error,
		"":        printer.Unknown,
		"WHATNEW": printer.Unknown,
	}

	for in, want := range cases {
		if got := mapState(in); got != want {
			t.Errorf("mapState(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEstimateElapsedFromProgress(t *testing.T) {
	// 50% done, 30 minutes remaining -> elapsed should also be ~30 minutes.
	got := estimateElapsedFromProgress(CachedPrint{McPercent: 50, McRemainingTime: 30})
	if want := 30 * time.Minute; got != want {
		t.Errorf("50%% progress: got %v, want %v", got, want)
	}

	// Missing/degenerate inputs must not produce a bogus estimate.
	for _, c := range []CachedPrint{
		{McPercent: 0, McRemainingTime: 30},
		{McPercent: 50, McRemainingTime: 0},
		{McPercent: 99, McRemainingTime: 30},
	} {
		if got := estimateElapsedFromProgress(c); got != 0 {
			t.Errorf("estimateElapsedFromProgress(%+v) = %v, want 0", c, got)
		}
	}
}
