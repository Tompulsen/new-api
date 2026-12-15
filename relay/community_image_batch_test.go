package relay

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type imageBatchReservation struct {
	chatOutputBillingReservation
	reserved, paid int
}

func (r *imageBatchReservation) Reserve(n int) error {
	r.reserved++
	return r.chatOutputBillingReservation.Reserve(n)
}

func (r *imageBatchReservation) Settle(n int) error {
	r.paid = n
	return r.chatOutputBillingReservation.Settle(n)
}

func TestCommunityImageBatch(t *testing.T) {
	require.NoError(t, i18n.Init())
	service.InitHttpClient()
	db := setupRelayChannelDB(t)
	require.NoError(t, db.AutoMigrate(&model.User{}))
	previous := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previous })
	for _, tc := range []struct {
		name                     string
		edit, disabled, external bool
		wantCalls, wantImages    int
	}{
		{"pair", false, false, false, 2, 2},
		{"references", true, false, false, 2, 2},
		{"mixed", false, false, false, 2, 2},
		{"partial", false, false, false, 2, 1},
		{"duplicate", false, false, false, 2, 1},
		{"url extension", false, false, false, 2, 2},
		{"single", false, false, false, 1, 1},
		{"all failed", true, false, false, 2, 0},
		{"native", false, true, false, 1, 1},
		{"external", false, false, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quantity := 2
			if tc.name == "single" {
				quantity = 1
			}
			var calls atomic.Int32
			both := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seq := calls.Add(1)
				if seq == 2 {
					close(both)
				}
				if tc.edit {
					if !assert.NoError(t, r.ParseMultipartForm(1024)) {
						return
					}
					defer r.MultipartForm.RemoveAll()
					assert.Equal(t, []string{"1"}, r.MultipartForm.Value["n"])
					assert.Equal(t, "test", r.FormValue("prompt"))
					assert.Equal(t, "gpt-image-2", r.FormValue("model"))
					for _, key := range []string{"image", "mask"} {
						f, _, err := r.FormFile(key)
						if !assert.NoError(t, err) {
							return
						}
						raw, err := io.ReadAll(f)
						f.Close()
						assert.NoError(t, err)
						assert.Equal(t, key+"-bytes", string(raw))
					}
				} else {
					var body dto.ImageRequest
					raw, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.NoError(t, common.Unmarshal(raw, &body))
					assert.Equal(t, "gpt-image-2", body.Model)
					assert.Equal(t, "3840x2160", body.Size)
					assert.Equal(t, "test", body.Prompt)
					assert.Equal(t, common.GetPointer(uint(quantity/tc.wantCalls)), body.N)
				}
				if tc.name == "pair" && seq == 1 {
					select {
					case <-both:
					case <-time.After(2 * time.Second):
						t.Error("requests did not overlap")
					}
				}
				w.Header().Set("Content-Type", "application/json")
				if tc.name == "all failed" {
					w.WriteHeader(503)
					return
				}
				if tc.name == "partial" && seq == 2 {
					io.WriteString(w, `{"data":[{"url":"http://127.0.0.1/bad"}]}`)
					return
				}
				if tc.name == "duplicate" {
					seq = 1
				}
				if tc.name == "url extension" && seq == 2 {
					io.WriteString(w, `{"image_urls":["https://images.example/2"],"usage":{"input_tokens":3,"output_tokens":7}}`)
					return
				}
				if tc.name == "mixed" && seq == 2 {
					io.WriteString(w, `{"data":{"b64_json":"iVBORw0KGgo="},"usage":{"input_tokens":3,"output_tokens":7}}`)
					return
				}
				fmt.Fprintf(w, `{"data":[{"url":"https://images.example/%d"}],"usage":{"input_tokens":3,"output_tokens":7,"total_tokens":10}}`, seq)
			}))
			defer upstream.Close()
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			var body bytes.Buffer
			path, content := "/v1/images/generations", "application/json"
			if tc.edit {
				path = "/v1/images/edits"
				mw := multipart.NewWriter(&body)
				for key, val := range map[string]string{"model": "gpt-image-2-4k", "n": "2", "prompt": "test"} {
					require.NoError(t, mw.WriteField(key, val))
				}
				for _, key := range []string{"image", "mask"} {
					part, err := mw.CreateFormFile(key, key+".png")
					require.NoError(t, err)
					_, err = io.WriteString(part, key+"-bytes")
					require.NoError(t, err)
				}
				require.NoError(t, mw.Close())
				content = mw.FormDataContentType()
			} else {
				fmt.Fprintf(&body, `{"model":"gpt-image-2-4k","size":"3840x2160","prompt":"test","n":%d}`, quantity)
			}
			c.Request = httptest.NewRequest(http.MethodPost, path, &body)
			c.Request.Header.Set("Content-Type", content)
			if !tc.external {
				c.Set(common.CommunityWalletUserKey, 43)
			}
			var setting dto.ChannelSettings
			if !tc.disabled {
				require.NoError(t, common.Unmarshal([]byte(`{"split_community_images":true}`), &setting))
			}
			common.SetContextKey(c, constant.ContextKeyChannelSetting, setting)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelId, 8)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gpt-image-2-4k")
			c.Set("model_mapping", `{"gpt-image-2-4k":"gpt-image-2"}`)
			mode := relayconstant.Path2RelayMode(path)
			req, err := helper.GetAndValidOpenAIImageRequest(c, mode)
			require.NoError(t, err)
			reservation := &imageBatchReservation{}
			const expr = `tier("image", fixed(0.15)) * image_count`
			info := &relaycommon.RelayInfo{
				UserId: 43, Request: req, OriginModelName: "gpt-image-2-4k",
				RelayMode: mode, RequestURLPath: path, RelayFormat: types.RelayFormatOpenAIImage,
				Billing: reservation, StartTime: time.Now(), UserQuota: 10000000,
				TieredBillingSnapshot: &billingexpr.BillingSnapshot{
					ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), BillingMode: "tiered_expr",
					EstimatedImageCount: common.GetPointer(quantity), GroupRatio: 1, QuotaPerUnit: 500000,
				},
			}
			info.PriceData.GroupRatioInfo.GroupRatio = 1
			apiErr := ImageHelper(c, info)
			assert.Equal(t, int32(tc.wantCalls), calls.Load())
			assert.Equal(t, 1, reservation.reserved)
			assert.Equal(t, 75000*quantity, reservation.held)
			assert.Equal(t, quantity, info.RequestedImageCount())
			if tc.wantImages == 0 {
				require.NotNil(t, apiErr)
				assert.Equal(t, "stop", service.DecideRelayRetry(c, apiErr, 3).Action)
				RefundFailedRequestBilling(c, info, apiErr)
				assert.Equal(t, 1, reservation.refunds)
				assert.Zero(t, reservation.held)
				assert.Zero(t, reservation.settlements)
				assert.False(t, c.Writer.Written())
				return
			}
			require.Nil(t, apiErr)
			var result struct {
				Data  []map[string]string `json:"data"`
				Usage dto.Usage           `json:"usage"`
			}
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
			assert.Len(t, result.Data, tc.wantImages)
			assert.Equal(t, 10*tc.wantImages, result.Usage.TotalTokens)
			assert.Equal(t, 1, reservation.settlements)
			assert.Equal(t, 75000*tc.wantImages, reservation.paid)
		})
	}
}
