package i18n

import (
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// PublicError localizes a fixed relay error without passing upstream text to the client.
func PublicError(c *gin.Context, status int, code string) (int, string) {
	status, key := types.PublicError(status, code)
	if err := Init(); err != nil {
		return status, key
	}
	id := publicErrorMessageIDs[key]
	if id == "" {
		return status, key
	}
	return status, T(c, id)
}
