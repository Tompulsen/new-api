package gemini

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// A native image can be repeated in several candidates, in Markdown, or in
// later stream frames. Keep only fingerprints, never whole base64 strings.
type geminiImageSet struct {
	seen         map[[sha256.Size]byte]struct{}
	community    bool
	reason, host string
}

var geminiMarkdownImage = regexp.MustCompile(`(?i)!\[[^\]\r\n]*\]\(\s*(?:(https?://[^\s)]+)|data[:]image/(?:png|jpeg|webp);base64,([a-z0-9+/=]+))\s*\)`)

func (images *geminiImageSet) add(source string, inline bool) {
	if images.reason != "" || len(images.seen) > dto.MaxImageN || source == "" {
		return
	}
	if !images.community && (strings.TrimSpace(source) == "" || (!inline && !strings.HasPrefix(source, "https://") && !strings.HasPrefix(source, "http://"))) {
		return
	}
	key := sha256.Sum256(common.StringToByteSlice(source))
	if _, exists := images.seen[key]; exists {
		return
	}
	if images.community {
		if len(images.seen) >= openai.MaxCommunityImageResults {
			images.reason = "image_count_exceeded"
			return
		}
		images.reason, images.host = openai.CommunityImageSourceFailure(source, inline)
	}
	images.seen[key] = struct{}{}
}

func (images *geminiImageSet) observe(response *dto.GeminiChatResponse) {
	for _, candidate := range response.Candidates {
		if images.community && candidate.FinishReason != nil && *candidate.FinishReason != "" && *candidate.FinishReason != "STOP" {
			images.reason = "incomplete_image_result"
			return
		}
		for _, part := range candidate.Content.Parts {
			if part.Thought {
				continue
			}
			if data := part.InlineData; data != nil {
				switch strings.ToLower(data.MimeType) {
				case "image/png", "image/jpeg", "image/webp":
					images.add(data.Data, true)
				}
			}
			if file := part.FileData; file != nil {
				switch strings.ToLower(file.MimeType) {
				case "", "image/png", "image/jpeg", "image/webp":
					images.add(file.FileUri, false)
				}
			}
			text := part.Text
			for images.reason == "" && len(images.seen) <= dto.MaxImageN && strings.Contains(text, "![") {
				match := geminiMarkdownImage.FindStringSubmatchIndex(text)
				if match == nil {
					break
				}
				if match[2] >= 0 {
					images.add(text[match[2]:match[3]], false)
				} else {
					images.add(text[match[4]:match[5]], true)
				}
				text = text[match[1]:]
			}
		}
	}
}

func communityGeminiBlocked(response *dto.GeminiChatResponse, body []byte) bool {
	if feedback := response.PromptFeedback; feedback != nil && feedback.BlockReason != nil && *feedback.BlockReason != "" {
		return true
	}
	// The delivery worker also rejects snake_case terminal events.
	if bytes.Contains(body, []byte(`"block_reason"`)) && ojson.GetBytesNoCopy(body, "prompt_feedback.block_reason").Str != "" {
		return true
	}
	if bytes.Contains(body, []byte(`"finish_reason"`)) {
		for _, candidate := range ojson.GetBytesNoCopy(body, "candidates").Array() {
			if finish := candidate.Get("finish_reason").Str; finish != "" && finish != "STOP" {
				return true
			}
		}
	}
	return false
}

func GeminiTextGenerationHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	// 读取响应体
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	logger.LogDebug(c, "Gemini native response body: %s", responseBody)
	if embedded := service.EmbeddedUpstreamError(responseBody); embedded != nil {
		return nil, embedded
	}

	// 解析为 Gemini 原生响应格式
	var geminiResponse dto.GeminiChatResponse
	err = common.Unmarshal(responseBody, &geminiResponse)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(ojson.GetBytes(responseBody, "modelVersion").Str)
	var grounding geminiGroundingCounter
	grounding.observe(&geminiResponse)
	grounding.commit(info)
	countGeminiBillableFunctionCalls(info, &geminiResponse)

	if len(geminiResponse.Candidates) == 0 && geminiResponse.PromptFeedback != nil && geminiResponse.PromptFeedback.BlockReason != nil {
		info.PerformanceBusinessRejection = true
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *geminiResponse.PromptFeedback.BlockReason))
	}

	// 计算使用量（优先上游 UsageMetadata，缺失时本地估算并保留 Gemini 计费语义）
	usage := buildUsageFromGeminiResponse(c, info, &geminiResponse)
	if snap := info.TieredBillingSnapshot; snap != nil && snap.EstimatedImageCount != nil {
		owner := c.GetInt(common.CommunityWalletUserKey)
		images := geminiImageSet{seen: make(map[[sha256.Size]byte]struct{}), community: owner > 0 && owner == info.UserId}
		images.observe(&geminiResponse)
		if images.community {
			if communityGeminiBlocked(&geminiResponse, responseBody) || len(images.seen) == 0 {
				images.reason = "missing_or_blocked_image"
			}
			if images.reason != "" {
				return nil, openai.RejectCommunityImageResult(c, images.reason, images.host)
			}
		}
		info.UpdateImageCount(int64(len(images.seen)))
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &usage, nil
}

func NativeGeminiEmbeddingHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	logger.LogDebug(c, "Gemini native embedding response body: %s", responseBody)
	if embedded := service.EmbeddedUpstreamError(responseBody); embedded != nil {
		return nil, embedded
	}

	var metadata *dto.GeminiEmbeddingUsageMetadata
	if info.IsGeminiBatchEmbedding {
		var geminiResponse dto.GeminiBatchEmbeddingResponse
		err = common.Unmarshal(responseBody, &geminiResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		metadata = geminiResponse.UsageMetadata
	} else {
		var geminiResponse dto.GeminiEmbeddingResponse
		err = common.Unmarshal(responseBody, &geminiResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		metadata = geminiResponse.UsageMetadata
	}

	var usage *dto.Usage
	if upstream := metadata.GeminiUsageMetadata(); upstream != nil {
		upstreamUsage := buildUsageFromGeminiMetadata(upstream, info.GetEstimatePromptTokens())
		usage = &upstreamUsage
	} else {
		usage = service.ResponseText2Usage(c, "", info.UpstreamModelName, info.GetEstimatePromptTokens())
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return usage, nil
}

func GeminiTextGenerationStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	helper.SetEventStreamHeaders(c)

	var images *geminiImageSet
	if snap := info.TieredBillingSnapshot; snap != nil && snap.EstimatedImageCount != nil {
		images = &geminiImageSet{seen: make(map[[sha256.Size]byte]struct{})}
	}
	usage, apiErr := geminiStreamHandler(c, info, resp, func(data string, geminiResponse *dto.GeminiChatResponse) bool {
		if images != nil {
			images.observe(geminiResponse)
		}
		err := helper.StringData(c, string(service.PublicRelayEvent(c, "", common.StringToByteSlice(data))))
		if err != nil {
			logger.LogError(c, common.LogText("failed to write stream data: %s", err.Error()))
			return false
		}
		info.SendResponseCount++
		return true
	})
	if apiErr == nil && images != nil && info.StreamStatus != nil {
		end := info.StreamStatus.EndReason
		if end == relaycommon.StreamEndReasonDone || end == relaycommon.StreamEndReasonEOF || len(images.seen) > info.RequestedImageCount() {
			info.UpdateImageCount(int64(len(images.seen)))
		}
	}
	return usage, apiErr
}
