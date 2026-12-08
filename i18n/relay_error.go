package i18n

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// PublicOpenAIError constructs a client response without copying provider fields.
func PublicOpenAIError(c *gin.Context, status int, code string) (int, types.OpenAIError) {
	status, message := PublicError(c, status, code)
	if c != nil {
		if id := c.GetString(common.RequestIdKey); id != "" {
			message = common.MessageWithRequestId(message, id)
		}
	}
	publicCode := types.PublicErrorCode(code)
	if publicCode == "" {
		publicCode = "request_failed"
	}
	return status, types.OpenAIError{Type: string(types.ErrorTypeNewAPIError), Code: string(publicCode), Message: message}
}

func PublicRelayErrorBody(c *gin.Context, format types.RelayFormat, status int, code string) (int, gin.H) {
	status, public := PublicOpenAIError(c, status, code)
	if format == types.RelayFormatClaude {
		kind := "api_error"
		switch status {
		case 400, 409, 413, 422:
			kind = "invalid_request_error"
		case 401:
			kind = "authentication_error"
		case 403:
			kind = "permission_error"
		case 404:
			kind = "not_found_error"
		case 429:
			kind = "rate_limit_error"
		case 529:
			kind = "overloaded_error"
		}
		return status, gin.H{"type": "error", "error": types.ClaudeError{Type: kind, Message: public.Message}}
	}
	return status, gin.H{"error": public}
}
