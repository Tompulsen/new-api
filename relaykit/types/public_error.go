package types

import "net/http"

// PublicErrorCode returns only classifications clients may receive. Never echo a
// provider's arbitrary code, which can itself contain diagnostics or credentials.
func PublicErrorCode(code string) ErrorCode {
	switch ErrorCode(code) {
	case ErrorCodeBadRequestBody:
		return ErrorCodeInvalidRequest
	case ErrorCodeSensitiveWordsDetected, "content_filter", "content_policy", "content_policy_violation", "safety", "DataInspectionFailed",
		"upstream_policy_refusal_text", "upstream_content_policy_reject", "upstream_safety_rejected":
		return ErrorCodePromptBlocked
	case ErrorCodeInvalidRequest, ErrorCodeRequestRejected, ErrorCodeResponseRejected,
		ErrorCodePromptBlocked, ErrorCodeAccessDenied, ErrorCodeModelNotFound, ErrorCodeInsufficientUserQuota, "upstream_image_result_invalid":
		return ErrorCode(code)
	default:
		return ""
	}
}

// PublicError selects a fixed English message (also its translation key). Only
// the numeric error status and a recognized classification affect the result.
func PublicError(status int, code string) (int, string) {
	if status < 400 || status > 599 {
		return http.StatusBadGateway, "Service temporarily unavailable."
	}
	if code == "upstream_image_result_invalid" {
		return status, "The upstream returned an invalid image result. This request will not be retried automatically. Please choose another model or try again later."
	}
	if status < 500 {
		switch PublicErrorCode(code) {
		case ErrorCodePromptBlocked:
			return status, "The request was blocked by the content policy."
		case ErrorCodeModelNotFound:
			return status, "Model not found."
		case ErrorCodeInsufficientUserQuota:
			return status, "Insufficient account quota."
		case ErrorCodeRequestRejected, ErrorCodeResponseRejected, ErrorCodeAccessDenied:
			return status, "Request denied."
		}
		switch code {
		case "token.invalid":
			return status, "Invalid API key."
		case "distributor.model_name_required":
			return status, "Please specify a model."
		case "distributor.token_model_forbidden", "distributor.token_no_model_access":
			return status, "This token cannot access the model."
		case string(ErrorCodeChannelInvalidKey), "invalid_api_key", "invalid_authentication":
			return status, "Service temporarily unavailable."
		}
	}
	switch status {
	case http.StatusBadRequest:
		if PublicErrorCode(code) == ErrorCodeInvalidRequest {
			return status, "Invalid request. Check the parameters."
		}
	case http.StatusUnauthorized:
		return status, "Authentication failed."
	case http.StatusForbidden:
		return status, "Request denied."
	case http.StatusNotFound:
		return status, "Resource not found."
	case http.StatusRequestEntityTooLarge:
		return status, "The request is too large."
	case http.StatusUnprocessableEntity:
		return status, "Request parameters could not be validated."
	case http.StatusTooManyRequests:
		return status, "Too many requests. Please try again later."
	case http.StatusInternalServerError:
		return status, "Internal service error."
	case http.StatusGatewayTimeout:
		if code == "task_timeout" {
			return status, "The wait timed out. Check the task result later."
		}
		return status, "The response timed out."
	}
	if status >= 500 {
		return status, "Service temporarily unavailable."
	}
	return status, "The request could not be completed."
}
