package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

func TestBuildTaskPluginViewRewritesOnlyStructuredTaskIDFields(t *testing.T) {
	const (
		privateTaskID = "upstream-task-123"
		publicTaskID  = "task_public_123"
		resultURL     = "https://cdn.example.com/results/upstream-task-123/video.mp4"
	)

	taskData, err := common.Marshal(map[string]any{
		"task_id": privateTaskID,
		"id":      privateTaskID,
		"taskId":  privateTaskID,
		"url":     resultURL,
		"message": "completed upstream-task-123",
		"nested": []any{
			map[string]any{
				"task_id": privateTaskID,
				"url":     resultURL,
			},
			privateTaskID,
		},
		privateTaskID: "opaque map key",
	})
	require.NoError(t, err)
	task := &model.Task{
		TaskID: publicTaskID,
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: privateTaskID,
		},
		Data: taskData,
	}

	view, err := BuildTaskPluginView(task)
	require.NoError(t, err)

	data, ok := view.Data.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, publicTaskID, data["task_id"])
	assert.Equal(t, publicTaskID, data["id"])
	assert.Equal(t, publicTaskID, data["taskId"])
	assert.Equal(t, resultURL, data["url"])
	assert.Equal(t, "completed upstream-task-123", data["message"])
	assert.Equal(t, "opaque map key", data[privateTaskID])

	nested, ok := data["nested"].([]any)
	require.True(t, ok)
	nestedData, ok := nested[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, publicTaskID, nestedData["task_id"])
	assert.Equal(t, resultURL, nestedData["url"])
	assert.Equal(t, privateTaskID, nested[1])

}

func TestBuildTaskPluginViewOmitsPrivatePollState(t *testing.T) {
	task := &model.Task{
		TaskID: "task_public_view",
		Data:   []byte(`{"ok":true}`),
		PrivateData: model.TaskPrivateData{
			PluginState:  []byte(`{"req_key":"secret"}`),
			PollFailures: 7,
		},
	}

	view, err := BuildTaskPluginView(task)
	require.NoError(t, err)
	encoded, err := common.Marshal(view)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, common.Unmarshal(encoded, &payload))
	assert.NotContains(t, payload, "plugin_state")
	assert.NotContains(t, payload, "poll_failures")
	assert.NotContains(t, payload, "private_data")
}

func TestBuildTaskPluginViewEncodesKeysInMapOrder(t *testing.T) {
	task := &model.Task{
		TaskID:     "task_public_order",
		Platform:   "fixture",
		Status:     model.TaskStatusSuccess,
		Progress:   "100%",
		FailReason: "none",
		CreatedAt:  1700000000,
		UpdatedAt:  1700000100,
		FinishTime: 1700000200,
		Data:       []byte(`{"b":1,"a":{"10":true,"2":false}}`),
	}

	view, err := BuildTaskPluginView(task)
	require.NoError(t, err)
	encoded, err := common.Marshal(view)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, common.Unmarshal(encoded, &payload))
	require.Len(t, payload, 9)
	reencoded, err := common.Marshal(payload)
	require.NoError(t, err)
	assert.Equal(t, string(reencoded), string(encoded))
}

func TestPublicTaskDataPreservesDeliveredImagesAndRedactsFailures(t *testing.T) {
	const raw = `{"data":[{"url":"https://cdn.example/delivered.png"},{"error":{"code":"private_code","status":429,"message":"provider-secret"},"url":"https://private.example/rejected","image_index":1}],"created":1234567890123456789}`
	data := []byte(raw)
	result := PublicTaskData(nil, data)
	assert.JSONEq(t, `{"data":[{"url":"https://cdn.example/delivered.png"},{"error":{"type":"new_api_error","param":"","code":"request_failed","message":"Too many requests. Please try again later."},"image_index":1}],"created":1234567890123456789}`, string(result))
	assert.Contains(t, string(result), "1234567890123456789")
	assert.Equal(t, raw, string(data))
}

func TestPublicTaskDataRebuildsBatchWithTopLevelFailure(t *testing.T) {
	raw := []byte(`{"error":{"status_code":429,"message":"provider-secret"},"message":"provider-secret","code":"provider-secret","debug":"provider-secret","headers":{"x-key":"provider-secret"},"data":[{"url":"https://cdn.example/delivered.png","trace":"provider-secret"},{"error":true,"url":"https://private.example/failure","message":"provider-secret"},{"debug":"provider-secret"}]}`)
	result := PublicTaskData(nil, raw)
	assert.NotContains(t, string(result), "provider-secret")
	assert.NotContains(t, string(result), "private.example")
	assert.Contains(t, string(result), "https://cdn.example/delivered.png")
	assert.Contains(t, string(result), "Too many requests.")
	for _, snapshot := range []string{`{"error":null,"data":[{"url":"image"}],"metadata":"retained"}`, `{"error":false,"data":[{"error":false,"url":"image"}],"metadata":"retained"}`} {
		assert.Equal(t, snapshot, string(PublicTaskData(nil, []byte(snapshot))))
	}
}
