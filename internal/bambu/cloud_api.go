package bambu

// This file holds the Bambu cloud REST API calls (login + task detail
// lookup) — everything that talks to https://api.bambulab.com/v1/... over
// plain HTTP, as opposed to transport.go which is strictly the MQTT wire
// plumbing shared by LAN and cloud modes.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// loginResult is the outcome of a login request: a token, or the LoginType
// Bambu wants next ("verifyCode" for an emailed code, "tfa" for an
// authenticator app).
type loginResult struct {
	AccessToken string `json:"accessToken"`
	LoginType   string `json:"loginType"`
}

// cloudLogin logs in with either {"account", "password"} or {"account", "code"}.
func cloudLogin(ctx context.Context, apiBase string, fields map[string]string) (loginResult, error) {
	var out loginResult
	err := cloudRequest(ctx, http.MethodPost, apiBase+"/v1/user-service/user/login", "", fields, &out)
	return out, err
}

// cloudSendCode asks Bambu to email a login code.
func cloudSendCode(ctx context.Context, apiBase, email string) error {
	return cloudRequest(ctx, http.MethodPost, apiBase+"/v1/user-service/user/sendemail/code", "",
		map[string]string{"email": email, "type": "codeLogin"}, nil)
}

// cloudUsername returns the MQTT username ("u_<uid>") the token belongs to.
// It doubles as a check that the token is still valid.
func cloudUsername(ctx context.Context, apiBase, token string) (string, error) {
	var out struct {
		Uid int64 `json:"uid"`
	}
	err := cloudRequest(ctx, http.MethodGet, apiBase+"/v1/design-user-service/my/preference", token, nil, &out)
	if err != nil {
		return "", err
	}
	if out.Uid == 0 {
		return "", fmt.Errorf("bambu cloud did not return a user id")
	}
	return fmt.Sprintf("u_%d", out.Uid), nil
}

// cloudError is a non-200 response from the Bambu cloud.
type cloudError struct {
	Status  int
	Code    int    `json:"code"`
	Message string `json:"error"`
}

func (e *cloudError) Error() string {
	return fmt.Sprintf("bambu cloud: HTTP %d (code %d) %s", e.Status, e.Code, e.Message)
}

func cloudRequest(ctx context.Context, method, url, token string, in, out any) error {
	var reqBody io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		reqBody = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		e := &cloudError{}
		_ = json.Unmarshal(body, e) // best effort: may be an HTML error page
		e.Status = resp.StatusCode
		return e
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("bambu cloud: unexpected response: %w", err)
	}
	return nil
}

// TaskDetailTimeLayout is the format used by the create_time/update_time
// fields, e.g. "2026-07-09 16:55:56". No timezone is included in the
// response, and time.Parse-ing it with this layout treats it as UTC — but
// it's actually the account's local time (confirmed UTC+8 in one real
// sample, by comparing create_time against TaskListEntry.StartTime for the
// same task; see BAMBU_CLOUD_TIMESTAMP_ISSUE.md). Parsing with this layout
// is a known, systematic offset error equal to whatever the account's real
// timezone is — only use it as an approximate fallback when TaskListEntry
// data (real UTC, via RFC3339) isn't available yet.
const TaskDetailTimeLayout = "2006-01-02 15:04:05"

// TaskDetail decodes the response of
// GET {apiBase}/v1/iot-service/api/user/task/{taskId}.
//
// The upstream OpenAPI spec (Doridian/OpenBambuAPI) documents this endpoint
// with an empty `type: object` placeholder — it does not define a schema.
// This shape was captured from a real device/account response rather than
// derived from documentation, so it should be accurate, but only reflects
// what one account/print produced; unexercised fields (e.g. multi-plate
// prints, error states) may still need adjustment.
type TaskDetail struct {
	Message    string            `json:"message"`
	Code       *int              `json:"code"`
	Error      *string           `json:"error"`
	Parent     int               `json:"parent"`
	ModelId    string            `json:"model_id"`
	ProjectId  string            `json:"project_id"`
	ProfileId  string            `json:"profile_id"`
	Status     string            `json:"status"`
	Name       string            `json:"name"`    // title, e.g. "小齒輪 _plate_1"
	Content    string            `json:"content"` // JSON-encoded {"info":{"name","printer","plate_idx","report_id"}}
	Context    TaskDetailContext `json:"context"`
	CreateTime string            `json:"create_time"` // see TaskDetailTimeLayout
	// UpdateTime is when the cloud record was last written (e.g. thumbnail
	// reprocessing), confirmed ~5.5h after the real print end in one sample —
	// it does not mean "when the print ended." Intentionally unused for that
	// purpose (see TaskListEntry.EndTime instead); kept only to document the
	// real API shape. See BAMBU_CLOUD_TIMESTAMP_ISSUE.md.
	UpdateTime string            `json:"update_time"`
	JobId      int64             `json:"job_id"` // matches CachedPrint.TaskID
	SubTask    []json.RawMessage `json:"sub_task"`
	Subtask    []json.RawMessage `json:"subtask"`
}

// TaskDetailContext holds the per-plate slicing/print details.
type TaskDetailContext struct {
	Plates    []TaskDetailPlate    `json:"plates"`
	Materials []TaskDetailMaterial `json:"materials"`
}

// TaskDetailPlate is one plate's print details (weight, estimated time,
// filaments, thumbnail). Most single-plate prints only populate index 0.
type TaskDetailPlate struct {
	Index      int                  `json:"index"`
	Name       string               `json:"name"`
	Thumbnail  TaskDetailPicture    `json:"thumbnail"`
	Prediction int                  `json:"prediction"` // estimated print time, seconds
	Weight     float64              `json:"weight"`     // grams
	Filaments  []TaskDetailFilament `json:"filaments"`
}

// TaskDetailPicture is a reference to an S3-hosted image (thumbnail, etc.).
// url is a presigned link that expires (X-Amz-Expires) — do not cache long
// term.
type TaskDetailPicture struct {
	Name   string `json:"name"`
	Dir    string `json:"dir"`
	Url    string `json:"url"`
	Bucket string `json:"bucket"`
}

// TaskDetailFilament describes one filament slot used by a plate.
type TaskDetailFilament struct {
	Id    string `json:"id"`
	Type  string `json:"type"`
	Color string `json:"color"`
	UsedM string `json:"used_m"` // meters, as a string
	UsedG string `json:"used_g"` // grams, as a string
}

// TaskDetailMaterial summarizes a material/color used in the task.
type TaskDetailMaterial struct {
	Color    string `json:"color"`
	Material string `json:"material"`
}

// currentPlate returns the plate this task's data should be read from. Real
// multi-plate selection would parse plate_idx out of Content, but nearly all
// single-plate prints only have one entry, so we just take the first one.
func (d *TaskDetail) currentPlate() *TaskDetailPlate {
	if d == nil || len(d.Context.Plates) == 0 {
		return nil
	}
	return &d.Context.Plates[0]
}

// TaskListEntry is one entry of GET {apiBase}/v1/user-service/my/tasks.
//
// Unlike TaskDetail (snake_case), this endpoint's JSON is camelCase — Bambu's
// undocumented cloud API is inconsistent between endpoints. This shape was
// originally sourced from community reverse-engineering (see
// https://github.com/Doridian/OpenBambuAPI/blob/main/cloud-http.md and
// https://github.com/coelacant1/Bambu-Lab-Cloud-API/blob/main/API_FILES_PRINTING.md)
// and has since been confirmed against real account traffic (StartTime/
// EndTime/CostTime; see BAMBU_CLOUD_TIMESTAMP_ISSUE.md) — still treat parse
// failures as "no data" rather than an error worth surfacing, since other
// fields remain unverified.
type TaskListEntry struct {
	Id        int64  `json:"id"` // matches TaskDetail.JobId / CachedPrint.TaskID
	DeviceId  string `json:"deviceId"`
	Status    int    `json:"status"`
	StartTime string `json:"startTime"` // RFC3339; real print start, unlike TaskDetail.CreateTime (queue/submission time)
	EndTime   string `json:"endTime"`   // RFC3339; real print end, unlike TaskDetail.UpdateTime
	// CostTime (seconds) is confirmed to be the slicer's static prediction —
	// identical to TaskDetailPlate.Prediction even when the actual run
	// (EndTime - StartTime) was drastically shorter (a failed/cancelled
	// print). Never a measured duration; do not use it as one. If real
	// elapsed time is needed, compute EndTime - StartTime instead. See
	// BAMBU_CLOUD_TIMESTAMP_ISSUE.md.
	CostTime int `json:"costTime"`
}

type TaskListResponse struct {
	Total int             `json:"total"`
	Hits  []TaskListEntry `json:"hits"`
}

// fetchTaskList calls the Bambu cloud task-list endpoint, authenticated with
// the given bearer token. The list is account-wide (covers every printer on
// the account), so callers must filter by DeviceId themselves.
func fetchTaskList(ctx context.Context, apiBase, token string) (*TaskListResponse, error) {
	url := apiBase + "/v1/user-service/my/tasks"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("task list request failed: status %d: %s", resp.StatusCode, string(body))
	}

	var list TaskListResponse
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("failed to parse task list: %w", err)
	}

	return &list, nil
}

// fetchTaskDetail calls the Bambu cloud task-detail endpoint for taskId,
// authenticated with the given bearer token (the same token used as the MQTT
// password in cloud mode).
func fetchTaskDetail(ctx context.Context, apiBase, token, taskId string) (*TaskDetail, error) {
	url := fmt.Sprintf("%s/v1/iot-service/api/user/task/%s", apiBase, taskId)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("task detail request failed: status %d: %s", resp.StatusCode, string(body))
	}

	var detail TaskDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		return nil, fmt.Errorf("failed to parse task detail: %w", err)
	}

	return &detail, nil
}
