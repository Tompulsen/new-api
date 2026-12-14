package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/tidwall/gjson"
)

func MidjourneyErrorWrapper(code int, desc string) *taskdto.MidjourneyResponse {
	return &taskdto.MidjourneyResponse{
		Code:        code,
		Description: desc,
	}
}

func MidjourneyErrorWithStatusCodeWrapper(code int, desc string, statusCode int) *taskdto.MidjourneyResponseWithStatusCode {
	return &taskdto.MidjourneyResponseWithStatusCode{
		StatusCode: statusCode,
		Response:   *MidjourneyErrorWrapper(code, desc),
	}
}

//// OpenAIErrorWrapper wraps an error into an OpenAIErrorWithStatusCode
//func OpenAIErrorWrapper(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	text := err.Error()
//	lowerText := strings.ToLower(text)
//	if !strings.HasPrefix(lowerText, "get file base64 from url") && !strings.HasPrefix(lowerText, "mime type is not supported") {
//		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
//			common.SysLog(fmt.Sprintf("error: %s", text))
//			text = "请求上游地址失败"
//		}
//	}
//	openAIError := dto.OpenAIError{
//		Message: text,
//		Type:    "new_api_error",
//		Code:    code,
//	}
//	return &dto.OpenAIErrorWithStatusCode{
//		Error:      openAIError,
//		StatusCode: statusCode,
//	}
//}
//
//func OpenAIErrorWrapperLocal(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	openaiErr := OpenAIErrorWrapper(err, code, statusCode)
//	openaiErr.LocalError = true
//	return openaiErr
//}

func ClaudeErrorWrapper(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	text := err.Error()
	lowerText := strings.ToLower(text)
	if !strings.HasPrefix(lowerText, "get file base64 from url") {
		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
			common.SysLog(common.LogText("error: %s", text))
			text = "request to the upstream address failed"
		}
	}
	claudeError := types.ClaudeError{
		Message: text,
		Type:    "new_api_error",
	}
	return &dto.ClaudeErrorWithStatusCode{
		Error:      claudeError,
		StatusCode: statusCode,
	}
}

func ClaudeErrorWrapperLocal(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	claudeErr := ClaudeErrorWrapper(err, code, statusCode)
	claudeErr.LocalError = true
	return claudeErr
}

// EmbeddedUpstreamError detects a top-level JSON error in a nominally successful
// response before it is written or billed. Nested fields may be generated content.
func EmbeddedUpstreamError(body []byte) *types.NewAPIError {
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		return nil
	}
	detail := ojson.GetBytesNoCopy(body, "error")
	if !HasEmbeddedError(detail) {
		return nil
	}
	err := EmbeddedUpstreamErrorFields(detail, ojson.GetBytesNoCopy(body, "status_code"), ojson.GetBytesNoCopy(body, "status"))
	if err != nil {
		err.UpstreamBody = string(body)
	}
	return err
}

// HasEmbeddedError recognizes a provider's explicit error while allowing
// protocols that use false, zero or an empty list to mark a successful reply.
func HasEmbeddedError(detail ojson.Result) bool {
	switch detail.Type {
	case ojson.JSON:
		return detail.IsObject() || detail.Get("0").Exists()
	case ojson.True:
		return true
	case ojson.Number:
		return detail.Num != 0
	case ojson.String:
		return detail.Str != ""
	default:
		return false
	}
}

// EmbeddedUpstreamErrorFields accepts the same top-level fields from a buffered
// or disk-backed response, without loading successful result data into memory.
func EmbeddedUpstreamErrorFields(detail, statusCode, responseStatus ojson.Result) *types.NewAPIError {
	if !HasEmbeddedError(detail) {
		return nil
	}
	var upstream types.OpenAIError
	if detail.IsObject() {
		_ = common.UnmarshalJsonStr(detail.Raw, &upstream)
	} else {
		upstream.Message = detail.Str
	}
	if upstream.Message == "" {
		upstream.Message = detail.Raw
	}
	return types.WithOpenAIError(upstream, EmbeddedErrorStatus(detail, statusCode, responseStatus))
}

// EmbeddedErrorStatus reads explicit HTTP statuses, including Google's error
// envelope. Other providers' numeric business codes are not HTTP statuses.
func EmbeddedErrorStatus(detail, statusCode, responseStatus ojson.Result) int {
	for _, field := range []ojson.Result{statusCode, responseStatus, detail.Get("status_code"), detail.Get("status")} {
		if n, err := strconv.Atoi(field.String()); err == nil && n >= 400 && n <= 599 {
			return n
		}
	}
	switch detail.Get("status").Str {
	case "CANCELLED", "UNKNOWN", "INVALID_ARGUMENT", "DEADLINE_EXCEEDED", "NOT_FOUND", "ALREADY_EXISTS", "PERMISSION_DENIED", "RESOURCE_EXHAUSTED", "FAILED_PRECONDITION", "ABORTED", "OUT_OF_RANGE", "UNIMPLEMENTED", "INTERNAL", "UNAVAILABLE", "DATA_LOSS", "UNAUTHENTICATED":
		if n := detail.Get("code"); n.Type == ojson.Number && n.Num >= 400 && n.Num <= 599 && n.Num == math.Trunc(n.Num) {
			return int(n.Num)
		}
	}
	return http.StatusBadGateway
}

// gjson also reads partial JSON. Only classify a complete error object, never a
// message containing a provider diagnostic or a fragment of generated content.
func upstreamErrorObject(body string) gjson.Result {
	if gjson.Valid(body) {
		if obj := gjson.Parse(body); obj.IsObject() {
			return obj
		}
	}
	return gjson.Result{}
}

func isPolicyRejection(obj gjson.Result) bool {
	// Preserve the provider-specific classification used by WithOpenAIError.
	if strings.HasPrefix(obj.Get("error.code").Str, "violation_fee.") || strings.HasPrefix(obj.Get("code").Str, "violation_fee.") {
		return false
	}
	for _, path := range []string{"error.code", "error.type", "error_code", "code", "type"} {
		if types.PublicErrorCode(obj.Get(path).Str) == types.ErrorCodePromptBlocked {
			return true
		}
	}
	return false
}

func RelayErrorHandler(ctx context.Context, resp *http.Response, showBodyWhenFail bool) (newApiErr *types.NewAPIError) {
	newApiErr = types.InitOpenAIError(types.ErrorCodeBadResponseStatusCode, resp.StatusCode)

	defer CloseResponseBodyGracefully(resp)
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	var errResponse dto.GeneralErrorResponse
	responseBodyText := string(responseBody)
	defer func() { newApiErr.UpstreamBody = responseBodyText }()
	responseBodyPreview := common.LocalLogPreview(responseBodyText)
	buildErrWithBody := func(message string) error {
		if message == "" {
			return fmt.Errorf("bad response status code %d, body: %s", resp.StatusCode, responseBodyText)
		}
		return fmt.Errorf("bad response status code %d, message: %s, body: %s", resp.StatusCode, message, responseBodyText)
	}

	err = common.Unmarshal(responseBody, &errResponse)
	if err == nil && common.GetJsonType(errResponse.Error) == "object" {
		// General format error (OpenAI, Anthropic, Gemini, etc.)
		oaiError := errResponse.TryToOpenAIError()
		if oaiError != nil {
			newApiErr = types.WithOpenAIError(*oaiError, resp.StatusCode)
			if showBodyWhenFail {
				newApiErr.Err = buildErrWithBody(newApiErr.Error())
			}
			return
		}
	}
	code := types.ErrorCodeBadResponseStatusCode
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && isPolicyRejection(upstreamErrorObject(responseBodyText)) {
		// A vendor may send only a code, or put it outside the OpenAI envelope.
		code = types.ErrorCodePromptBlocked
	} else if err != nil {
		if showBodyWhenFail {
			newApiErr.Err = buildErrWithBody("")
		} else {
			logger.LogError(ctx, common.LogText("bad response status code %d, body: %s", resp.StatusCode, responseBodyPreview))
			newApiErr.Err = fmt.Errorf("bad response status code %d", resp.StatusCode)
		}
		return
	}
	message := errResponse.ToMessage()
	if message == "" && code == types.ErrorCodePromptBlocked {
		_, message = types.PublicError(resp.StatusCode, string(code))
	} else if message == "" {
		// The body parsed as JSON but carried no usable error message; log the
		// raw body so the upstream failure remains diagnosable.
		logger.LogError(ctx, common.LogText("bad response status code %d with empty error message, body: %s", resp.StatusCode, responseBodyPreview))
	}
	newApiErr = types.NewOpenAIError(errors.New(message), code, resp.StatusCode)
	if showBodyWhenFail {
		newApiErr.Err = buildErrWithBody(newApiErr.Error())
	}
	return
}

func ResetStatusCode(newApiErr *types.NewAPIError, statusCodeMappingStr string) {
	if newApiErr == nil {
		return
	}
	if statusCodeMappingStr == "" || statusCodeMappingStr == "{}" {
		return
	}
	statusCodeMapping := make(map[string]any)
	err := common.Unmarshal([]byte(statusCodeMappingStr), &statusCodeMapping)
	if err != nil {
		return
	}
	if newApiErr.StatusCode == http.StatusOK {
		return
	}
	codeStr := strconv.Itoa(newApiErr.StatusCode)
	if value, ok := statusCodeMapping[codeStr]; ok {
		intCode, ok := parseStatusCodeMappingValue(value)
		if !ok {
			return
		}
		newApiErr.StatusCode = intCode
	}
}

func parseStatusCodeMappingValue(value any) (int, bool) {
	switch v := value.(type) {
	case string:
		if v == "" {
			return 0, false
		}
		statusCode, err := strconv.Atoi(v)
		if err != nil {
			return 0, false
		}
		return statusCode, true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case json.Number:
		statusCode, err := strconv.Atoi(v.String())
		if err != nil {
			return 0, false
		}
		return statusCode, true
	default:
		return 0, false
	}
}

func TaskErrorWrapperLocal(err error, code string, statusCode int) *taskdto.TaskError {
	openaiErr := TaskErrorWrapper(err, code, statusCode)
	openaiErr.LocalError = true
	return openaiErr
}

// TaskErrorWrapper masks the upstream addresses of the task channel in network
// errors; see common.MaskSensitiveInfo.
func TaskErrorWrapper(err error, code string, statusCode int, upstreamURLs ...string) *taskdto.TaskError {
	text := err.Error()
	if code == "fail_to_fetch_task" && statusCode >= 400 && statusCode < 500 && isPolicyRejection(upstreamErrorObject(text)) {
		code = string(types.ErrorCodePromptBlocked)
	}
	lowerText := strings.ToLower(text)
	if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
		common.SysLog(common.LogText("error: %s", text))
		//text = "请求上游地址失败"
		text = common.MaskSensitiveInfo(text, upstreamURLs...)
	}
	//避免暴露内部错误
	taskError := &taskdto.TaskError{
		Code:       code,
		Message:    text,
		StatusCode: statusCode,
		Error:      err,
	}

	return taskError
}

// TaskErrorFromAPIError 将 PreConsumeBilling 返回的 NewAPIError 转换为 TaskError。
func TaskErrorFromAPIError(apiErr *types.NewAPIError) *taskdto.TaskError {
	if apiErr == nil {
		return nil
	}
	return &taskdto.TaskError{
		Code:       string(apiErr.GetErrorCode()),
		Message:    apiErr.Err.Error(),
		StatusCode: apiErr.StatusCode,
		Error:      apiErr.Err,
	}
}
