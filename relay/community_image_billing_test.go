package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommunityImageFailureRefundsWithoutSettlementOrReplay(t *testing.T) {
	require.NoError(t, i18n.Init())
	service.InitHttpClient()
	for _, body := range []string{
		`{"data":[{"url":"http://192.168.1.4/result.png?token=secret"}]}`,
		`{"data":[]}`,
		`{"data":[{"url":"https://images.example/ok.png"},{"url":"http://[::1]/bad.png"}]}`,
	} {
		var requests atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(upstream.Close)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/images/edits", nil)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set(common.CommunityWalletUserKey, 3530)
		common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
		common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture-key")
		common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-image-2")
		reservation := &chatOutputBillingReservation{held: 10000}
		info := &relaycommon.RelayInfo{
			UserId: 3530, Request: &dto.ImageRequest{Model: "gpt-image-2", Prompt: "test"},
			OriginModelName: "gpt-image-2", RelayFormat: types.RelayFormatOpenAIImage,
			RelayMode: relayconstant.RelayModeImagesEdits, RequestURLPath: c.Request.URL.Path, Billing: reservation,
		}
		apiErr := ImageHelper(c, info)
		require.NotNil(t, apiErr)
		assert.Equal(t, types.ErrorCode("upstream_image_result_invalid"), apiErr.GetErrorCode())
		assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		assert.Equal(t, "stop", service.DecideRelayRetry(c, apiErr, 3).Action)
		assert.Equal(t, int32(1), requests.Load())
		assert.Zero(t, reservation.settlements)
		assert.False(t, c.Writer.Written())
		assert.NotContains(t, apiErr.Error(), "secret")
		status, public := i18n.PublicRelayErrorBody(c, info.RelayFormat, apiErr.StatusCode, string(apiErr.GetErrorCode()))
		assert.Equal(t, http.StatusBadGateway, status)
		safeError := public["error"].(types.OpenAIError)
		assert.Equal(t, "upstream_image_result_invalid", safeError.Code)
		assert.Contains(t, safeError.Message, "invalid image result")
		encoded, err := common.Marshal(public)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "secret")
		assert.NotContains(t, string(encoded), "192.168")
		assert.Same(t, apiErr, RefundFailedRequestBilling(c, info, apiErr))
		assert.Equal(t, 1, reservation.refunds)
		assert.Zero(t, reservation.held)
	}
}
