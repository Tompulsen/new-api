package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// TaskFailureClassification extracts only an HTTP status and a public error
// code from persisted diagnostics. Older tasks often have only free text.
func TaskFailureClassification(task *model.Task) (int, string) {
	var status int
	var code string
	reason := task.FailReason
	var prefixStatus int
	if rest, ok := strings.CutPrefix(reason, "status_code="); ok {
		n, detail, _ := strings.Cut(rest, ",")
		prefixStatus, _ = strconv.Atoi(n)
		reason = detail
	}
	var blocked bool
	for _, obj := range []gjson.Result{upstreamErrorObject(string(task.Data)), upstreamErrorObject(reason)} {
		blocked = blocked || isPolicyRejection(obj)
		for _, path := range []string{"error.code", "error_code", "code"} {
			if public := types.PublicErrorCode(obj.Get(path).Str); public != "" && public != types.ErrorCodePromptBlocked {
				code = string(public)
				break
			}
		}
		for _, path := range []string{"error.status_code", "error.status", "error.http_status", "error.httpStatus", "status_code", "status", "http_status", "httpStatus"} {
			if n, err := strconv.Atoi(obj.Get(path).String()); err == nil && n >= 400 && n <= 599 && status == 0 {
				status = n
				break
			}
		}
	}
	if status == 0 || (prefixStatus >= 500 && prefixStatus <= 599) {
		status = prefixStatus
	}
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	if blocked && status < 500 {
		code = string(types.ErrorCodePromptBlocked)
	}
	return status, code
}

// PublicTaskFailure includes the error status when a successful query returns a failed task.
func PublicTaskFailure(c *gin.Context, task *model.Task) string {
	status, code := TaskFailureClassification(task)
	status, message := i18n.PublicError(c, status, code)
	return fmt.Sprintf("status_code=%d, %s", status, message)
}

// PublicTaskVideo returns the host-owned video fields and a safe failure detail.
func PublicTaskVideo(c *gin.Context, task *model.Task) *kitdto.OpenAIVideo {
	video := task.ToOpenAIVideo()
	if task.Status == model.TaskStatusFailure {
		video.Error = &kitdto.OpenAIVideoError{Code: "task_failed", Message: PublicTaskFailure(c, task)}
	}
	return video
}

// PublicTaskData projects errors embedded in non-failed task snapshots. A batch
// may finish successfully after delivering some images and rejecting others.
func PublicTaskData(c *gin.Context, data json.RawMessage) json.RawMessage {
	// An escaped key may spell "error" without a literal match. In that case
	// keep the full projection, just as for batches with a literal error key.
	if !bytes.Contains(data, []byte(`"error"`)) && bytes.IndexByte(data, '\\') < 0 {
		return data
	}
	projected := data
	if detail := gjson.GetBytes(data, "error"); detail.Type != gjson.Null {
		projected = PublicRelayEvent(c, "", data)
	}
	failed := !bytes.Equal(projected, data)
	items := gjson.GetBytes(data, "data")
	if !items.IsArray() {
		return projected
	}
	var batch []json.RawMessage
	var encodeErr error
	items.ForEach(func(index, item gjson.Result) bool {
		if item.Get("error").Type != gjson.Null {
			value := []byte(item.Raw)
			public := PublicRelayEvent(c, "", value)
			if !bytes.Equal(public, value) {
				if failed {
					batch = append(batch, public)
				} else {
					projected, encodeErr = sjson.SetRawBytes(projected, "data."+strconv.FormatInt(index.Int(), 10), public)
				}
				return encodeErr == nil
			}
		}
		if failed {
			// On a failed batch only completed images are deliverable. Sibling
			// metadata, request IDs and headers can contain the original failure.
			image := make(map[string]string)
			for _, key := range []string{"url", "b64_json"} {
				if field := item.Get(key); field.Type == gjson.String && field.Str != "" {
					image[key] = field.Str
				}
			}
			if len(image) > 0 {
				encoded, _ := common.Marshal(image)
				batch = append(batch, encoded)
			}
		}
		return true
	})
	if failed && len(batch) > 0 {
		entries, err := common.Marshal(batch)
		if err != nil {
			return nil
		}
		projected, encodeErr = sjson.SetRawBytes(projected, "data", entries)
	}
	if encodeErr != nil {
		return nil
	}
	return projected
}

// BuildTaskPluginView converts a persisted task into the deliberately narrow
// public shape permitted at JavaScript plugin boundaries.
func BuildTaskPluginView(task *model.Task) (dto.TaskView, error) {
	return BuildTaskPluginViewForRequest(nil, task)
}

func BuildTaskPluginViewForRequest(c *gin.Context, task *model.Task) (dto.TaskView, error) {
	createdAt := task.CreatedAt
	if createdAt == 0 {
		createdAt = task.SubmitTime
	}
	view := dto.TaskView{
		TaskID:     task.TaskID,
		Platform:   string(task.Platform),
		Status:     string(task.Status),
		Progress:   task.Progress,
		CreatedAt:  createdAt,
		UpdatedAt:  task.UpdatedAt,
		FinishedAt: task.FinishTime,
	}
	if task.Status == model.TaskStatusFailure {
		view.FailReason = PublicTaskFailure(c, task)
		view.Data = map[string]any{"status": "failed", "error": map[string]any{"code": "task_failed", "message": view.FailReason}}
		return view, nil
	}
	if len(task.Data) > 0 {
		if err := common.Unmarshal(PublicTaskData(c, task.Data), &view.Data); err != nil {
			return dto.TaskView{}, err
		}
		view.Data = replacePrivateTaskID(view.Data, task.PrivateData.UpstreamTaskID, task.TaskID)
	}
	return view, nil
}

// replacePrivateTaskID rewrites exact private IDs only in known task-ID fields.
// Map keys and opaque strings, including URLs containing the ID, are preserved.
func replacePrivateTaskID(value any, privateTaskID, publicTaskID string) any {
	if privateTaskID == "" || privateTaskID == publicTaskID {
		return value
	}
	switch typed := value.(type) {
	case []any:
		replaced := make([]any, len(typed))
		for index, item := range typed {
			replaced[index] = replacePrivateTaskID(item, privateTaskID, publicTaskID)
		}
		return replaced
	case map[string]any:
		replaced := make(map[string]any, len(typed))
		for key, item := range typed {
			if (key == "id" || key == "task_id" || key == "taskId") && item == privateTaskID {
				replaced[key] = publicTaskID
				continue
			}
			replaced[key] = replacePrivateTaskID(item, privateTaskID, publicTaskID)
		}
		return replaced
	default:
		return value
	}
}

// IsLegacyTaskResultURL recognizes completed artifacts stored in older tasks' failure field.
func IsLegacyTaskResultURL(value string) bool {
	value = strings.TrimSpace(value)
	return len(value) >= len("https://") && strings.EqualFold(value[:len("https://")], "https://") ||
		len(value) >= len("http://") && strings.EqualFold(value[:len("http://")], "http://") ||
		len(value) >= len("data:") && strings.EqualFold(value[:len("data:")], "data:")
}
