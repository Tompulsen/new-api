package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
)

// SplitCommunityImages is limited to authenticated, per-image community requests.
func SplitCommunityImages(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if info == nil || info.ChannelMeta == nil || info.ChannelType != constant.ChannelTypeOpenAI || !info.ChannelSetting.SplitCommunityImages || info.IsStream ||
		info.OriginModelName == service.MidjourneyImageModel || info.UserId <= 0 || c.GetInt(common.CommunityWalletUserKey) != info.UserId ||
		info.ChannelSetting.PassThroughBodyEnabled || model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return false
	}
	if snap := info.TieredBillingSnapshot; snap != nil && snap.BillingMode == "tiered_expr" {
		return snap.EstimatedImageCount != nil
	}
	return info.PriceData.UsePrice
}

type communityImagePart struct {
	payload   json.RawMessage
	usage     dto.Usage
	failure   *types.NewAPIError
	requestID string
}

// DoCommunityImageBatch shares only immutable input bytes. The parent owns the reservation and response.
func DoCommunityImageBatch(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, data []byte, form io.Reader) (*http.Response, int64, *types.NewAPIError) {
	count := info.RequestedImageCount()
	if count < 2 || count > MaxCommunityImageResults {
		return nil, 0, RejectCommunityImageResult(c, "invalid_image_count", "")
	}
	var body io.Reader
	if data != nil {
		single, err := ojson.SetBytes(data, "n", 1)
		if err != nil {
			return nil, 0, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		body = bytes.NewReader(single)
	} else if buf, ok := form.(*bytes.Buffer); ok {
		body = bytes.NewReader(buf.Bytes())
	} else {
		return nil, 0, RejectCommunityImageResult(c, "invalid_image_request", "")
	}
	template, err := channel.NewAPIRequest(adaptor, c, info, body)
	if err != nil {
		return nil, 0, types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer template.Body.Close()
	common.SetContextKey(c, constant.ContextKeyUpstreamRequestOrigin, template.URL.Scheme+"://"+template.URL.Host)
	parts := make([]communityImagePart, count)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range parts {
		slots <- struct{}{}
		ctx := c.Copy()
		ctx.Request = c.Request.WithContext(c.Request.Context())
		ctx.Request.Body = http.NoBody
		wg.Go(func() {
			defer func() {
				<-slots
				if recover() != nil {
					parts[i].failure = types.NewOpenAIError(errors.New("image request failed"), types.ErrorCodeDoRequestFailed, http.StatusBadGateway)
				}
			}()
			req := template.Clone(ctx.Request.Context())
			reader, err := template.GetBody()
			if err != nil {
				parts[i].failure = types.NewError(err, types.ErrorCodeReadRequestBodyFailed)
				return
			}
			req.Body = reader
			for _, key := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
				if value := req.Header.Get(key); value != "" {
					req.Header.Set(key, fmt.Sprintf("%s-%d", value, i+1))
				}
			}
			parts[i] = requestCommunityImage(ctx, info, req)
		})
	}
	wg.Wait()
	result := struct {
		Created int64             `json:"created"`
		Data    []json.RawMessage `json:"data"`
		Usage   dto.Usage         `json:"usage"`
	}{Created: time.Now().Unix()}
	seen := make(map[[sha256.Size]byte]bool, count)
	var delivered int64
	var failure *types.NewAPIError
	for _, part := range parts {
		if part.failure != nil {
			failure = part.failure
			logger.LogWarn(c, common.LogText("Community image request failed: channel=%d status=%d code=%s", info.ChannelId, failure.StatusCode, failure.GetErrorCode()))
			continue
		}
		// A provider may replay the same image with different metadata. Only settle it once.
		source := ojson.GetBytesNoCopy(part.payload, "b64_json").Str
		if source == "" || !validCommunityInlineImage(source) {
			source = ojson.GetBytesNoCopy(part.payload, "url").Str
		}
		fingerprint := sha256.Sum256(common.StringToByteSlice(source))
		if seen[fingerprint] {
			continue
		}
		seen[fingerprint] = true
		if delivered == 0 {
			c.Set(common.UpstreamRequestIdKey, part.requestID)
		}
		delivered++
		result.Data = append(result.Data, part.payload)
		u := &result.Usage
		u.PromptTokens = addImageTokens(u.PromptTokens, part.usage.PromptTokens)
		u.CompletionTokens = addImageTokens(u.CompletionTokens, part.usage.CompletionTokens)
		u.TotalTokens = addImageTokens(u.TotalTokens, part.usage.TotalTokens)
		u.PromptTokensDetails.CachedTokens = addImageTokens(u.PromptTokensDetails.CachedTokens, part.usage.PromptTokensDetails.CachedTokens)
		u.PromptTokensDetails.ImageTokens = addImageTokens(u.PromptTokensDetails.ImageTokens, part.usage.PromptTokensDetails.ImageTokens)
		u.PromptTokensDetails.TextTokens = addImageTokens(u.PromptTokensDetails.TextTokens, part.usage.PromptTokensDetails.TextTokens)
		u.CompletionTokenDetails.ImageTokens = addImageTokens(u.CompletionTokenDetails.ImageTokens, part.usage.CompletionTokenDetails.ImageTokens)
		u.CompletionTokenDetails.TextTokens = addImageTokens(u.CompletionTokenDetails.TextTokens, part.usage.CompletionTokenDetails.TextTokens)
	}
	if delivered == 0 {
		types.ErrOptionWithSkipRetry()(failure)
		return nil, 0, failure
	}
	result.Usage.InputTokens = result.Usage.PromptTokens
	result.Usage.OutputTokens = result.Usage.CompletionTokens
	result.Usage.InputTokensDetails = &result.Usage.PromptTokensDetails
	result.Usage.OutputTokensDetails = &result.Usage.CompletionTokenDetails
	raw, err := common.Marshal(result)
	if err != nil {
		return nil, 0, types.NewError(err, types.ErrorCodeBadResponseBody, types.ErrOptionWithSkipRetry())
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(raw)), ContentLength: int64(len(raw)),
	}, delivered, nil
}

func addImageTokens(total, additional int) int {
	return common.QuotaFromFloat(float64(total) + float64(max(0, additional)))
}

func requestCommunityImage(c *gin.Context, info *relaycommon.RelayInfo, req *http.Request) communityImagePart {
	resp, err := channel.DoRequest(c, req, info)
	if err != nil {
		return communityImagePart{failure: types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusBadGateway)}
	}
	if resp.StatusCode != http.StatusOK {
		return communityImagePart{failure: service.RelayErrorHandler(req.Context(), resp, false)}
	}
	defer service.CloseResponseBodyGracefully(resp)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return communityImagePart{failure: RejectCommunityImageResult(c, "unexpected_image_stream", "")}
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 96<<20+1))
	if err != nil || len(raw) > 96<<20 {
		return communityImagePart{failure: RejectCommunityImageResult(c, "invalid_image_response", "")}
	}
	var part communityImagePart
	var envelope struct {
		Usage dto.Usage `json:"usage"`
	}
	if common.Unmarshal(raw, &envelope) != nil {
		return communityImagePart{failure: RejectCommunityImageResult(c, "invalid_image_json", "")}
	}
	if embedded := service.EmbeddedUpstreamError(raw); embedded != nil {
		return communityImagePart{failure: embedded}
	}
	count, reason, host := validateCommunityImageResult(raw)
	if reason != "" {
		return communityImagePart{failure: RejectCommunityImageResult(c, reason, host)}
	}
	if count != 1 {
		return communityImagePart{failure: RejectCommunityImageResult(c, "unexpected_image_count", "")}
	}
	if openaiImageResponseCount(raw) == 1 {
		part.payload = common.StringToByteSlice(ojson.GetBytesNoCopy(raw, "data").Array()[0].Raw)
	} else {
		part.payload, err = common.Marshal(map[string]string{"url": ojson.GetBytesNoCopy(raw, "image_urls.0").Str})
		if err != nil {
			return communityImagePart{failure: RejectCommunityImageResult(c, "invalid_image_url", "")}
		}
	}
	part.requestID = c.GetString(common.UpstreamRequestIdKey)
	part.usage = envelope.Usage
	normalizeOpenAIUsage(&part.usage)
	return part
}
