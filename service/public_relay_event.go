package service

import (
	"errors"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// relayEventFailure identifies a protocol error without interpreting user-
// generated content. A failed terminal can still carry successful output.
func relayEventFailure(obj ojson.Result, eventType string) (failure *types.NewAPIError, detail ojson.Result, failedResponse bool) {
	detail = obj.Get("error")
	failedResponse = eventType == "response.failed" || obj.Get("response.status").Str == "failed"
	response := obj.Get("response")
	if !failedResponse && obj.Get("status").Str == "failed" {
		failedResponse = true
		response = obj
	}
	if (failedResponse || eventType == "response.error") && detail.Type == ojson.Null {
		detail = response.Get("error")
		if detail.Type == ojson.Null {
			detail = response.Get("status_details.error")
		}
	}
	explicitError := HasEmbeddedError(detail)
	if !failedResponse && !explicitError {
		switch eventType {
		case "error", "upstream_error", "response.error", "image_generation.partial_failed":
		default:
			return nil, detail, false
		}
	}
	statusCode, status := obj.Get("status_code"), obj.Get("status")
	if statusCode.Type == ojson.Null {
		statusCode = response.Get("status_code")
	}
	if failure = EmbeddedUpstreamErrorFields(detail, statusCode, status); failure != nil {
		return
	}
	message := obj.Get("message").Str
	if message == "" && explicitError {
		message = detail.Raw
	}
	if message == "" {
		message = "Upstream response failed."
	}
	code := obj.Get("code").String()
	return types.NewOpenAIError(errors.New(message), types.ErrorCode(code), EmbeddedErrorStatus(detail, statusCode, status)), detail, failedResponse
}

// UpstreamRelayEventError extracts the original diagnostic for internal logging
// and retry decisions; it never serializes the full response or its outputs.
func UpstreamRelayEventError(eventType string, data []byte) *types.NewAPIError {
	obj := ojson.GetBytesNoCopy(data, "@this")
	if eventType == "" {
		eventType = obj.Get("type").Str
	}
	failure, _, _ := relayEventFailure(obj, strings.ToLower(strings.TrimSpace(eventType)))
	if failure != nil {
		// A terminal can contain a previously delivered image or generated
		// text. Preserve all diagnostic fields without copying model output
		// into the error log.
		diagnostic := data
		for _, path := range []string{"output", "response.output"} {
			if obj.Get(path).IsArray() {
				if trimmed, err := ojson.DeleteBytes(diagnostic, path); err == nil {
					diagnostic = trimmed
				}
			}
		}
		failure.UpstreamBody = string(diagnostic)
	}
	return failure
}

// RecordUpstreamRelayEvent keeps the first provider failure for this request
// in the same operator log as a failed HTTP request. The original frame still
// drives the stream's accounting and terminal handling.
func RecordUpstreamRelayEvent(c *gin.Context, info *relaycommon.RelayInfo, eventType string, data []byte) {
	if !constant.ErrorLogEnabled || c == nil || info == nil {
		return
	}
	if attempt, ok := c.Get("stream_error_logged_attempt"); ok && attempt == info.RetryIndex {
		return
	}
	if failure := UpstreamRelayEventError(eventType, data); failure != nil {
		c.Set("stream_error_logged_attempt", info.RetryIndex)
		RecordRelayErrorLog(c, info.GetChannelID(), failure, info)
	}
}

// PublicRelayEvent rebuilds provider failures from public fields. Successful
// events pass through unchanged, including generated text containing errors.
func PublicRelayEvent(c *gin.Context, eventType string, data []byte) []byte {
	obj := ojson.GetBytesNoCopy(data, "@this")
	if eventType == "" {
		eventType = obj.Get("type").Str
	}
	eventType = strings.ToLower(strings.TrimSpace(eventType))
	failure, detail, failedResponse := relayEventFailure(obj, eventType)
	if failure == nil {
		return data
	}
	status, public := i18n.PublicOpenAIError(c, failure.StatusCode, string(failure.GetErrorCode()))
	event := gin.H{}
	for _, key := range []string{"sequence_number", "image_index"} {
		if value := obj.Get(key); value.Type == ojson.Number {
			event[key] = value.Int()
		}
	}
	switch {
	case failedResponse && (obj.Get("response").IsObject() || eventType == "response.failed"):
		nested := obj.Get("response")
		response := gin.H{"status": "failed", "error": public}
		if usage := nested.Get("usage"); usage.IsObject() {
			counts := gin.H{}
			for _, key := range []string{"input_tokens", "output_tokens", "total_tokens"} {
				if count := usage.Get(key); count.Type == ojson.Number {
					counts[key] = count.Int()
				}
			}
			response["usage"] = counts
		}
		if output := publicCompletedOutput(nested.Get("output")); len(output) > 0 {
			response["output"] = output
		}
		switch eventType {
		case "response.done", "response.completed":
			event["type"] = eventType
		default:
			event["type"] = "response.failed"
		}
		if nested.Get("status_details").Type != ojson.Null {
			response["status_details"] = gin.H{"type": "failed", "error": public}
		}
		event["response"] = response
	case (eventType == "error" || eventType == "response.error") && detail.Type == ojson.Null:
		event["type"], event["code"], event["message"] = "error", public.Code, public.Message
	case eventType == "" && detail.Get("code").Type == ojson.Number && detail.Get("status").Type == ojson.String:
		event["error"] = gin.H{"code": status, "message": public.Message}
	default:
		if eventType == "image_generation.partial_failed" {
			event["type"] = eventType
		} else if eventType != "" {
			event["type"] = "error"
		}
		if obj.Get("status").Type == ojson.Number {
			event["status"] = status
		}
		event["error"] = public
	}
	encoded, _ := common.Marshal(event)
	return encoded
}

// publicCompletedOutput keeps delivered model content and tool arguments when
// a terminal also reports failure. Provider diagnostics may occur at any depth.
func publicCompletedOutput(items ojson.Result) []gin.H {
	var output []gin.H
	for _, item := range items.Array() {
		kind, state := item.Get("type").Str, item.Get("status").Str
		switch kind {
		case "image_generation_call":
			if result := item.Get("result"); state == "completed" && result.Type == ojson.String {
				output = append(output, gin.H{"type": kind, "status": state, "result": result.Str})
			}
		case "function_call":
			if state == "completed" {
				output = append(output, gin.H{"type": kind, "status": state, "name": item.Get("name").Str, "arguments": item.Get("arguments").Str, "call_id": item.Get("call_id").Str})
			}
		case "message":
			if item.Get("role").Str != "assistant" {
				continue
			}
			var content []gin.H
			for _, part := range item.Get("content").Array() {
				switch part.Get("type").Str {
				case "output_text", "text":
					if text := part.Get("text"); text.Type == ojson.String {
						content = append(content, gin.H{"type": part.Get("type").Str, "text": text.Str})
					}
				case "refusal":
					if text := part.Get("refusal"); text.Type == ojson.String {
						content = append(content, gin.H{"type": "refusal", "refusal": text.Str})
					}
				}
			}
			if len(content) > 0 {
				message := gin.H{"type": kind, "role": "assistant", "content": content}
				switch state {
				case "completed", "in_progress", "incomplete":
					message["status"] = state
				}
				output = append(output, message)
			}
		}
	}
	return output
}
