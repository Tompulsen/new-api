package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPublicPolicyRejection(t *testing.T) {
	const blocked = "The request was blocked by the content policy."
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"provider code", `{"code":"DataInspectionFailed","message":"private"}`, 400, blocked},
		{"code without message", `{"error":{"code":"content_policy_violation"}}`, 400, blocked},
		{"type with numeric code", `{"error":{"type":"content_policy","code":451,"message":"private"}}`, 451, blocked},
		{"top level type", `{"type":"safety"}`, 422, blocked},
		{"plain message", `{"message":"content_policy"}`, 400, "The request could not be completed."},
		{"fee classification", `{"error":{"type":"content_policy","code":"violation_fee.grok.csam","message":"private"}}`, 400, "The request could not be completed."},
		{"malformed", `{"code":"prompt_blocked"} trailing`, 400, "The request could not be completed."},
		{"server error", `{"error":{"code":"prompt_blocked"}}`, 503, "Service temporarily unavailable."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := TaskErrorWrapper(errors.New(tc.body), "fail_to_fetch_task", tc.status)
			relay := RelayErrorHandler(context.Background(), &http.Response{
				StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body)),
			}, false)
			require.NotNil(t, relay)
			assert.Equal(t, tc.body, relay.UpstreamBody)
			if tc.name == "type with numeric code" {
				assert.Equal(t, float64(451), relay.ToOpenAIError().Code)
				assert.Equal(t, "content_policy", relay.ToOpenAIError().Type)
			}
			for _, code := range []string{task.Code, string(relay.GetErrorCode())} {
				_, message := types.PublicError(tc.status, code)
				assert.Equal(t, tc.want, message)
				assert.Equal(t, tc.want == blocked, types.PublicErrorCode(code) == types.ErrorCodePromptBlocked)
			}
		})
	}
}

func TestStoredPolicyRejection(t *testing.T) {
	for _, tc := range []struct {
		name, data, reason string
		status             int
		code               string
	}{
		{"prefixed JSON", "", `status_code=400, {"error":{"code":"content_filter"}}`, 400, "prompt_blocked"},
		{"type only", `{"error":{"status":400,"type":"content_policy","code":451}}`, "", 400, "prompt_blocked"},
		{"validation", `{"error":{"status":400,"code":"invalid_request"}}`, "", 400, "invalid_request"},
		{"text only", "", `status_code=400, content_policy`, 400, ""},
		{"malformed", "", `status_code=400, {"code":"content_filter"} trailing`, 400, ""},
		{"server error", `{"error":{"status":503,"code":"content_policy"}}`, "", 503, ""},
		{"explicit server status", "", `status_code=503, {"error":{"status":400,"type":"content_policy"}}`, 503, ""},
		{"unconfirmed status", `{"error":{"type":"content_policy"}}`, "", 502, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, code := TaskFailureClassification(&model.Task{Data: []byte(tc.data), FailReason: tc.reason})
			assert.Equal(t, tc.status, status)
			assert.Equal(t, tc.code, code)
		})
	}
}

func TestResetStatusCode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		statusCode       int
		statusCodeConfig string
		expectedCode     int
	}{
		{
			name:             "map string value",
			statusCode:       429,
			statusCodeConfig: `{"429":"503"}`,
			expectedCode:     503,
		},
		{
			name:             "map int value",
			statusCode:       429,
			statusCodeConfig: `{"429":503}`,
			expectedCode:     503,
		},
		{
			name:             "skip invalid string value",
			statusCode:       429,
			statusCodeConfig: `{"429":"bad-code"}`,
			expectedCode:     429,
		},
		{
			name:             "skip status code 200",
			statusCode:       200,
			statusCodeConfig: `{"200":503}`,
			expectedCode:     200,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			newAPIError := &types.NewAPIError{
				StatusCode: tc.statusCode,
			}
			ResetStatusCode(newAPIError, tc.statusCodeConfig)
			require.Equal(t, tc.expectedCode, newAPIError.StatusCode)
		})
	}
}

func TestRelayErrorHandlerTruncatesInvalidJSONBodyInLog(t *testing.T) {
	withDebugEnabled(t, false)

	body := strings.Repeat("b", common.LocalLogContentLimit+256)
	var logBuffer bytes.Buffer

	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, "bad response status code 500", newAPIError.Error())
	require.Contains(t, logBuffer.String(), "[truncated")
	require.Contains(t, logBuffer.String(), fmt.Sprintf("original_length=%d", len(body)))
	require.NotContains(t, logBuffer.String(), strings.Repeat("b", common.LocalLogContentLimit+1))
}

func TestRelayErrorHandlerKeepsStructuredErrorMessage(t *testing.T) {
	message := strings.Repeat("c", common.LocalLogContentLimit+256)
	body := `{"message":"` + message + `"}`
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, message, newAPIError.Error())
}

func TestRelayErrorHandlerKeepsOpenAIErrorMessage(t *testing.T) {
	message := strings.Repeat("d", common.LocalLogContentLimit+256)
	body := `{"error":{"message":"` + message + `","type":"server_error","code":"server_error"}}`
	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.Equal(t, message, newAPIError.Error())
}

func TestRelayErrorHandlerKeepsInvalidJSONBodyInDebugLog(t *testing.T) {
	withDebugEnabled(t, true)

	body := strings.Repeat("e", common.LocalLogContentLimit+256)
	var logBuffer bytes.Buffer

	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	resp := &http.Response{
		StatusCode: http.StatusInternalServerError,
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	newAPIError := RelayErrorHandler(context.Background(), resp, false)

	require.NotNil(t, newAPIError)
	require.NotContains(t, logBuffer.String(), "[truncated")
	require.Contains(t, logBuffer.String(), body)
}

func withDebugEnabled(t *testing.T, enabled bool) {
	t.Helper()

	oldDebug := common.DebugEnabled
	common.DebugEnabled = enabled
	t.Cleanup(func() {
		common.DebugEnabled = oldDebug
	})
}
