package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// OpenaiImageHandler handles non-streaming OpenAI image responses
// (generations/edits), returning the parsed usage for billing.
func OpenaiImageHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	var responseBody []byte
	var err error
	// Leave room for ReadFrom's last EOF probe. Cap the initial allocation
	// even if a provider advertises a larger or inaccurate response length.
	if resp.ContentLength >= 64<<10 {
		var buffer bytes.Buffer
		buffer.Grow(int(min(resp.ContentLength, 16<<20)) + bytes.MinRead)
		_, err = buffer.ReadFrom(resp.Body)
		responseBody = buffer.Bytes()
	} else {
		responseBody, err = io.ReadAll(resp.Body)
	}
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	if timing := info.ImageTiming; timing != nil {
		timing.BodyMS = common.GetPointer(time.Since(info.StartTime).Milliseconds())
		timing.BodyBytes = len(responseBody)
	}

	var usageResp struct {
		Usage   dto.Usage       `json:"usage"`
		Error   any             `json:"error"`
		Timings json.RawMessage `json:"timings"`
	}
	err = common.Unmarshal(responseBody, &usageResp)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if embedded := service.EmbeddedUpstreamError(responseBody); embedded != nil {
		return nil, embedded
	}
	communityCount, invalid := communityImageResultCount(c, info, responseBody)
	if invalid != nil {
		return nil, invalid
	}

	if info.OriginModelName == service.MidjourneyImageModel {
		responseBody, err = midjourneyImageResult(c, info, responseBody, communityCount)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		}
		// The grid and its four automatic crops are one paid task.
		info.UpdateImageCount(1)
	} else {
		info.UpdateImageCount(openaiImageResponseCount(responseBody))
	}

	normalizeOpenAIUsage(&usageResp.Usage)
	if info.ChannelType == constant.ChannelTypeOpenAI {
		// Only the optional llama.cpp timing fragment needs decoding. An
		// incompatible extension must not reject an otherwise valid image.
		if usageResp.Usage.PromptTokensDetails.CachedTokens == 0 && len(usageResp.Timings) > 0 {
			var timings struct {
				CachedTokens int `json:"cache_n"`
			}
			if common.Unmarshal(usageResp.Timings, &timings) == nil {
				usageResp.Usage.PromptTokensDetails.CachedTokens = timings.CachedTokens
			}
		}
	} else {
		applyUsagePostProcessing(info, &usageResp.Usage, responseBody)
	}

	if timing := info.ImageTiming; timing != nil {
		timing.VerifiedMS = common.GetPointer(time.Since(info.StartTime).Milliseconds())
		// Like JSON-as-SSE, frt marks the first response ready for output,
		// independently of when the upstream returned its headers.
		info.SetFirstResponseTime()
	}
	service.IOCopyBytesGracefully(c, resp, responseBody)
	if timing := info.ImageTiming; timing != nil {
		timing.WriteMS = common.GetPointer(time.Since(info.StartTime).Milliseconds())
	}
	return &usageResp.Usage, nil
}

func midjourneyImageResult(c *gin.Context, info *relaycommon.RelayInfo, body []byte, communityCount int) ([]byte, error) {
	var result struct {
		Created   json.RawMessage `json:"created,omitempty"`
		Data      json.RawMessage `json:"data,omitempty"`
		ImageURLs json.RawMessage `json:"image_urls,omitempty"`
		Usage     json.RawMessage `json:"usage,omitempty"`
		TaskID    string          `json:"task_id,omitempty"`
		Buttons   []string        `json:"buttons,omitempty"`
		Mode      string          `json:"mode"`
	}
	mj := helper.MidjourneyImage(c)
	if mj == nil || common.Unmarshal(body, &result) != nil {
		return nil, fmt.Errorf("invalid Midjourney response")
	}
	// Validate direct responses for pick detection too, without applying the
	// community delivery policy to otherwise valid direct image responses.
	community := communityCount > 0
	single := communityCount == 1
	if !community {
		count, reason, _ := validateCommunityImageResult(body)
		if reason != "" && openaiImageResponseCount(body) == 0 {
			return nil, fmt.Errorf("missing Midjourney image")
		}
		single = reason == "" && count == 1
	}
	result.Mode = mj.Mode
	returned, decision := len(result.Buttons), "missing_task"
	if mj.V9 {
		// V9 delivers images only, even if the response includes grid controls.
		result.TaskID, result.Buttons, decision = "", nil, "v9_images_only"
	} else if result.TaskID == "" {
		result.Buttons = nil
	} else {
		task := service.MidjourneyImageTask{
			ID: result.TaskID, UserID: info.UserId, ChannelID: info.ChannelId,
			Group:     common.GetContextKeyString(c, constant.ContextKeyUsingGroup),
			AutoGroup: common.GetContextKeyString(c, constant.ContextKeyAutoGroup),
			Mode:      mj.Mode, Buttons: result.Buttons,
		}
		decision = mj.ResolveResultButtons(&task, community, single)
		token, err := task.Seal()
		if err != nil {
			return nil, err
		}
		result.TaskID, result.Buttons = token, task.AvailableButtons(community)
	}
	if community && info.ImageTiming != nil {
		action := mj.Button
		if action == "" {
			action = "generate"
		}
		info.ImageTiming.Midjourney = &relaycommon.MidjourneyResultSummary{
			Action: action, Images: communityCount, Returned: returned, Available: len(result.Buttons), Decision: decision,
		}
	}
	return common.Marshal(result)
}

// openaiImageResponseCount counts billable images in an OpenAI-format image
// response body. An object-shaped data is one image when it carries url or
// b64_json. For arrays the count is the larger of the url-bearing and the
// b64_json-bearing entry counts: a standard response uses one response_format
// so this equals the entry count, an upstream that splits one image into a url
// entry and a b64_json entry bills once, and entries without any image payload
// bill nothing. A zero result leaves the requested quantity in place because
// UpdateImageCount ignores non-positive counts.
func openaiImageResponseCount(responseBody []byte) int64 {
	data := ojson.GetBytesNoCopy(responseBody, "data")
	if data.IsObject() {
		if openaiImageDataHasField(data, "url") || openaiImageDataHasField(data, "b64_json") {
			return 1
		}
		return 0
	}
	if !data.IsArray() {
		return 0
	}
	var urls, b64s int64
	data.ForEach(func(_, item ojson.Result) bool {
		if openaiImageDataHasField(item, "url") {
			urls++
		}
		if openaiImageDataHasField(item, "b64_json") {
			b64s++
		}
		return true
	})
	return max(urls, b64s)
}

// openaiImageDataHasField reports whether an image data entry carries a
// non-empty string value for field.
func openaiImageDataHasField(item ojson.Result, field string) bool {
	value := item.Get(field)
	return value.Type == ojson.String && value.Raw != `""`
}

// normalizeOpenAIUsage maps the OpenAI Images usage shape (input_tokens /
// output_tokens / input_tokens_details / output_tokens_details) onto the
// canonical prompt/completion fields. It is used only on the OpenAI image
// relay paths (generations/edits, streaming and non-streaming): the image
// API never returns prompt_tokens / completion_tokens, so the overwrite (=)
// semantics here are equivalent to the previous additive (+=) behavior while
// avoiding any future double-counting if both field sets are ever populated.
// Do not reuse this on chat/embedding paths without revisiting the overwrite
// semantics.
func normalizeOpenAIUsage(usage *dto.Usage) {
	if usage == nil {
		return
	}
	if usage.InputTokens != 0 {
		usage.PromptTokens = usage.InputTokens
	}
	if usage.OutputTokens != 0 {
		usage.CompletionTokens = usage.OutputTokens
	}
	if usage.InputTokensDetails != nil {
		usage.PromptTokensDetails = usage.InputTokensDetails.Clone()
	}
	if usage.OutputTokensDetails != nil {
		usage.CompletionTokenDetails = *usage.OutputTokensDetails
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
}

func OpenaiImageStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid image stream response"))
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return OpenaiImageHandler(c, info, resp)
	}
	if !strings.Contains(contentType, "text/event-stream") {
		return openaiImageJSONAsStreamHandler(c, info, resp)
	}
	// Reuse the shared streaming engine (helper.StreamScannerHandler) so the
	// image streaming path gets the same ping keepalive, streaming-timeout
	// watchdog, client-disconnect detection, panic recovery and goroutine
	// cleanup as every other relay stream. The scanner delivers only the
	// "data:" payload, so the SSE "event:" line is rebuilt from the JSON "type"
	// field (real OpenAI image events keep event == type).
	usage := &dto.Usage{}
	var lastStreamData []byte
	var completedImages int64

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		raw := common.StringToByteSlice(data)
		lastStreamData = raw
		service.RecordUpstreamRelayEvent(c, info, "", raw)
		if failure := service.UpstreamRelayEventError("", raw); failure != nil {
			// Record the error as a soft error; the scanner drives the final
			// EndReason. HasErrors() flags the failure for logging/handling.
			sr.Error(failure)
		}
		var chunk struct {
			Type  string    `json:"type"`
			Usage dto.Usage `json:"usage"`
		}
		if err := common.Unmarshal(raw, &chunk); err == nil {
			normalizeOpenAIUsage(&chunk.Usage)
			if service.ValidUsage(&chunk.Usage) {
				usage = &chunk.Usage
			}
			if chunk.Type == "image_generation.completed" || chunk.Type == "image_edit.completed" {
				completedImages++
			}
		}
		if err := writeOpenaiImageStreamChunk(c, raw); err != nil {
			sr.Stop(err)
		}
	})

	// StreamScannerHandler consumes the upstream [DONE]; re-emit it so the
	// client still receives a terminal data: [DONE].
	if info.StreamStatus != nil && info.StreamStatus.EndReason == relaycommon.StreamEndReasonDone {
		helper.Done(c)
	}

	applyUsagePostProcessing(info, usage, lastStreamData)
	// Only trust completedImages when upstream finished the stream (done/eof).
	// On client-side aborts (client_gone, or handler_stop from a failed client
	// write) the counter undercounts what upstream actually generated and
	// charged, so keep the requested n — otherwise a client could pay for one
	// image by disconnecting right after the first completed event. The abort
	// guard only blocks lowering the charge: if completed events already
	// exceed the recorded n, bill the higher actual count regardless.
	if info.StreamStatus != nil {
		upstreamFinished := info.StreamStatus.EndReason == relaycommon.StreamEndReasonDone ||
			info.StreamStatus.EndReason == relaycommon.StreamEndReasonEOF
		if upstreamFinished || completedImages > int64(info.RequestedImageCount()) {
			info.UpdateImageCount(completedImages)
		}
	}
	return usage, nil
}

// writeOpenaiImageStreamChunk rebuilds the SSE frame for an image stream chunk:
// it emits an "event:" line derived from the JSON "type" field (when present)
// followed by the verbatim "data:" payload, mirroring helper.ResponseChunkData.
func writeOpenaiImageStreamChunk(c *gin.Context, data []byte) error {
	data = service.PublicRelayEvent(c, "", data)
	var payload struct {
		Type string `json:"type"`
	}
	_ = common.Unmarshal(data, &payload)
	if eventName := strings.TrimSpace(payload.Type); eventName != "" {
		return helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: eventName}, string(data))
	}
	return helper.StringData(c, string(data))
}

func openaiImageJSONAsStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}

	// Only decode usage/error. Do not Unmarshal data[] into dto.ImageResponse —
	// b64_json values are large and would be copied into Go strings then
	// re-marshaled for each SSE event.
	var usageResp dto.SimpleResponse
	if err := common.Unmarshal(responseBody, &usageResp); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}
	if embedded := service.EmbeddedUpstreamError(responseBody); embedded != nil {
		return nil, embedded
	}
	normalizeOpenAIUsage(&usageResp.Usage)
	applyUsagePostProcessing(info, &usageResp.Usage, responseBody)

	info.UpdateImageCount(openaiImageResponseCount(responseBody))

	helper.SetEventStreamHeaders(c)
	c.Status(http.StatusOK)

	created := ojson.GetBytes(responseBody, "created").Int()
	if created == 0 {
		created = time.Now().Unix()
	}
	if info != nil {
		info.SetFirstResponseTime()
	}

	validUsage := service.ValidUsage(&usageResp.Usage)
	var usageJSON []byte
	if validUsage {
		usageJSON, err = common.Marshal(usageResp.Usage)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	// ojson.Result.Array returns the element list for an array and a single
	// element for an object-shaped data. The results share memory with
	// responseBody, which stays unchanged here, so the fields are forwarded
	// without copying. Entries without url or b64_json carry no image and are
	// not forwarded.
	emitted := 0
	for _, image := range ojson.GetBytesNoCopy(responseBody, "data").Array() {
		if !openaiImageDataHasField(image, "url") && !openaiImageDataHasField(image, "b64_json") {
			continue
		}
		payload := ojson.NewDocString(`{"type":"image_generation.completed"}`)
		if err := payload.Set("created_at", created); err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if validUsage {
			if err := payload.SetRawBytes("usage", usageJSON); err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		// The event keeps its field order with b64_json last. The Doc writes
		// the event once, so the large blob is copied only into the output.
		for _, field := range []string{"url", "revised_prompt", "b64_json"} {
			value := image.Get(field)
			if value.Type != ojson.String || value.Raw == `""` {
				continue
			}
			if err := payload.SetRaw(field, value.Raw); err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		if writeErr := helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: "image_generation.completed"}, payload.String()); writeErr != nil {
			if info != nil && info.StreamStatus != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, writeErr)
			}
			return &usageResp.Usage, nil
		}
		emitted++
	}
	if err := writeOpenaiImageStreamDone(c); err != nil {
		if info != nil && info.StreamStatus != nil {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
		}
		return &usageResp.Usage, nil
	}
	if info != nil {
		info.ReceivedResponseCount += emitted
		if info.StreamStatus == nil {
			info.StreamStatus = relaycommon.NewStreamStatus()
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
	}
	return &usageResp.Usage, nil
}

func writeOpenaiImageStreamDone(c *gin.Context) error {
	return helper.StringData(c, "[DONE]")
}
