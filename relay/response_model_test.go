package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relay/channel/gemini"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponseModelComparisonAndLog(t *testing.T) {
	for _, tc := range []struct {
		name     string
		models   []string
		returned string
		mismatch bool
	}{
		{name: "absent", models: []string{"", "  "}},
		{name: "requested model", models: []string{"requested"}, returned: "requested"},
		{name: "mapped model", models: []string{"mapped"}, returned: "mapped"},
		{name: "different model", models: []string{"other"}, returned: "other", mismatch: true},
		{name: "case differs", models: []string{"Requested"}, returned: "Requested"},
		{name: "requested prefix", models: []string{"requested-2026-09-01"}, returned: "requested-2026-09-01"},
		{name: "mapped case differs", models: []string{"MAPPED"}, returned: "MAPPED"},
		{name: "mapped prefix", models: []string{"mapped-2026-09-01"}, returned: "mapped-2026-09-01"},
		{name: "reverse prefix still warns", models: []string{"request"}, returned: "request", mismatch: true},
		{name: "suffix", models: []string{"other-requested"}, returned: "other-requested"},
		{name: "provider path", models: []string{"vendor/requested"}, returned: "vendor/requested"},
		{name: "provider path case differs", models: []string{"vendor/REQUESTED"}, returned: "vendor/REQUESTED"},
		{name: "provider path with dated mapped model", models: []string{"vendor/mapped-2026-09-01"}, returned: "vendor/mapped-2026-09-01", mismatch: true},
		{name: "nested provider path", models: []string{"accounts/vendor/models/requested"}, returned: "accounts/vendor/models/requested"},
		{name: "provider path reverse prefix still warns", models: []string{"vendor/request"}, returned: "vendor/request", mismatch: true},
		{name: "provider path other model still warns", models: []string{"vendor/other"}, returned: "vendor/other", mismatch: true},
		{name: "provider path only still warns", models: []string{"vendor/"}, returned: "vendor/", mismatch: true},
		{name: "compatible difference survives matching frames", models: []string{"mapped", "Requested", "", "requested"}, returned: "Requested"},
		{name: "warning supersedes compatible difference", models: []string{"Requested", "other"}, returned: "other", mismatch: true},
		{name: "compatible difference cannot erase warning", models: []string{"other", "Requested"}, returned: "other", mismatch: true},
		{name: "mismatch survives later frames", models: []string{"mapped", "other", "", "requested"}, returned: "other", mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &relaycommon.RelayInfo{
				OriginModelName: "requested",
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "mapped", IsModelMapped: true},
			}
			for _, name := range tc.models {
				info.ObserveResponseModel(name)
			}
			other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1)
			var stored struct {
				ResponseModel *relaycommon.ResponseModel `json:"response_model"`
			}
			require.NoError(t, common.UnmarshalJsonStr(other.JSONString(), &stored))
			if tc.returned == "" {
				assert.Nil(t, stored.ResponseModel)
				return
			}
			require.NotNil(t, stored.ResponseModel)
			assert.Equal(t, &relaycommon.ResponseModel{
				RequestedModel: "requested", UpstreamModel: "mapped", ReturnedModel: tc.returned,
			}, stored.ResponseModel)
			assert.NotContains(t, other.JSONString(), "mismatch")
			assert.Equal(t, tc.mismatch, stored.ResponseModel.Mismatch())
			assert.Equal(t, "mapped", info.UpstreamModelName)
		})
	}
}

func TestResponseModelLogOmitsUnchangedModel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		upstream string
		returned string
		mapped   bool
		record   bool
	}{
		{name: "same model", upstream: "requested", returned: "requested"},
		{name: "no upstream name", returned: "requested"},
		{name: "mapped model", upstream: "mapped", returned: "mapped", mapped: true, record: true},
		{name: "mapped response echoes request", upstream: "mapped", returned: "requested", mapped: true, record: true},
		{name: "prefix difference", upstream: "requested", returned: "requested-2026-09-01", record: true},
		{name: "case difference", upstream: "requested", returned: "REQUESTED", record: true},
		{name: "mismatch", upstream: "requested", returned: "other", record: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &relaycommon.RelayInfo{
				OriginModelName: "requested",
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: tc.upstream, IsModelMapped: tc.mapped},
			}
			info.ObserveResponseModel(tc.returned)
			other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1)
			require.NotNil(t, info.ResponseModel)
			assert.Equal(t, float64(1), other.Snapshot()["model_ratio"])
			if tc.record {
				assert.Equal(t, *info.ResponseModel, other.Snapshot()["response_model"])
			} else {
				assert.NotContains(t, other.Snapshot(), "response_model")
			}
		})
	}
}

func TestResponseModelEmptyExpectedNamesDoNotMatchEveryPrefix(t *testing.T) {
	for _, tc := range []struct{ requested, upstream string }{
		{}, {upstream: "mapped"}, {requested: "requested"},
	} {
		t.Run(tc.requested+"/"+tc.upstream, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				OriginModelName: tc.requested,
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: tc.upstream},
			}
			info.ObserveResponseModel("other")
			require.NotNil(t, info.ResponseModel)
			assert.True(t, info.ResponseModel.Mismatch())
		})
	}
}

func TestResponseModelExpectedProviderPath(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested string
		upstream  string
		returned  string
		mismatch  bool
	}{
		{name: "requested carries provider path", requested: "vendor/requested", returned: "requested", mismatch: true},
		{name: "same provider path on both sides", requested: "vendor/requested", returned: "vendor/requested-2026-09-01"},
		{name: "provider path alone does not match", requested: "vendor/requested", returned: "vendor", mismatch: true},
		{name: "different model behind same provider still warns", requested: "vendor/requested", returned: "vendor/other", mismatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				OriginModelName: tc.requested,
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: tc.upstream},
			}
			info.ObserveResponseModel(tc.returned)
			require.NotNil(t, info.ResponseModel)
			assert.Equal(t, tc.returned, info.ResponseModel.ReturnedModel)
			assert.Equal(t, tc.mismatch, info.ResponseModel.Mismatch())
		})
	}
}

func TestResponseModelRetryResetsObservation(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "requested")
	info := &relaycommon.RelayInfo{OriginModelName: "requested"}
	info.InitChannelMeta(c)
	info.ObserveResponseModel("other")
	require.True(t, info.ResponseModel.Mismatch())
	info.InitChannelMeta(c)
	assert.Nil(t, info.ResponseModel)
	info.ObserveResponseModel("requested")
	assert.False(t, info.ResponseModel.Mismatch())
}

func TestResponseModelHandlersCaptureBeforeConversion(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	chat := `{"id":"chat_1","model":"returned","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`
	chatStream := "data: " + `{"id":"chat_1","model":"returned","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}` + "\n\ndata: " + `{"id":"chat_1","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}` + "\n\ndata: [DONE]\n\n"
	responses := `{"id":"resp_1","model":"returned","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}`
	responsesStream := "data: " + `{"type":"response.created","response":{"id":"resp_1","model":"returned"}}` + "\n\ndata: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}` + "\n\n"
	claudeBody := `{"id":"msg_1","type":"message","model":"returned","role":"assistant","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":3}}`
	claudeStream := "data: " + `{"type":"message_start","message":{"id":"msg_1","type":"message","model":"returned","role":"assistant","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}` + "\n\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}` + "\n\ndata: " + `{"type":"message_stop"}` + "\n\n"
	geminiBody := `{"modelVersion":"returned","candidates":[{"content":{"role":"model","parts":[{"text":"hello"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`
	geminiStream := "data: " + geminiBody + "\n\n"
	for _, tc := range []struct {
		name    string
		body    string
		format  types.RelayFormat
		stream  bool
		handler func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
	}{
		{"chat", chat, types.RelayFormatOpenAI, false, openai.OpenaiHandler},
		{"chat stream", chatStream, types.RelayFormatOpenAI, true, openai.OaiStreamHandler},
		{"responses", responses, types.RelayFormatOpenAIResponses, false, openai.OaiResponsesHandler},
		{"responses stream", responsesStream, types.RelayFormatOpenAIResponses, true, openai.OaiResponsesStreamHandler},
		{"responses to chat", responses, types.RelayFormatOpenAI, false, openai.OaiResponsesToChatHandler},
		{"responses to chat stream", responsesStream, types.RelayFormatOpenAI, true, openai.OaiResponsesToChatStreamHandler},
		{"responses buffered to chat", responsesStream, types.RelayFormatOpenAI, false, openai.OaiResponsesToChatBufferedStreamHandler},
		{"chat to responses", chat, types.RelayFormatOpenAIResponses, false, openai.OaiChatToResponsesHandler},
		{"chat to responses stream", chatStream, types.RelayFormatOpenAIResponses, true, openai.OaiChatToResponsesStreamHandler},
		{"claude", claudeBody, types.RelayFormatClaude, false, func(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
			return claude.ClaudeHandler(c, resp, info)
		}},
		{"claude stream", claudeStream, types.RelayFormatClaude, true, func(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
			return claude.ClaudeStreamHandler(c, resp, info)
		}},
		{"claude to responses stream", claudeStream, types.RelayFormatOpenAIResponses, true, func(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
			return claude.ClaudeResponsesStreamHandler(c, resp, info)
		}},
		{"gemini", geminiBody, types.RelayFormatGemini, false, gemini.GeminiTextGenerationHandler},
		{"gemini stream", geminiStream, types.RelayFormatGemini, true, gemini.GeminiTextGenerationStreamHandler},
		{"gemini to chat", geminiBody, types.RelayFormatOpenAI, false, gemini.GeminiChatHandler},
		{"gemini to responses", geminiBody, types.RelayFormatOpenAIResponses, false, gemini.GeminiResponsesHandler},
		{"gemini to responses stream", geminiStream, types.RelayFormatOpenAIResponses, true, gemini.GeminiResponsesStreamHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			info := &relaycommon.RelayInfo{
				OriginModelName: "requested", RelayFormat: tc.format, RelayMode: relayconstant.RelayModeChatCompletions,
				IsStream: tc.stream, DisablePing: true, StartTime: time.Now(),
				ChannelMeta:         &relaycommon.ChannelMeta{UpstreamModelName: "mapped"},
				ThinkingContentInfo: relaycommon.ThinkingContentInfo{IsFirstThinkingContent: true},
			}
			usage, apiErr := tc.handler(c, info, &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))})
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 5, usage.TotalTokens)
			require.NotNil(t, info.ResponseModel)
			assert.Equal(t, &relaycommon.ResponseModel{RequestedModel: "requested", UpstreamModel: "mapped", ReturnedModel: "returned"}, info.ResponseModel)
			assert.True(t, info.ResponseModel.Mismatch())
			other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1)
			assert.Equal(t, *info.ResponseModel, other.Snapshot()["response_model"])
		})
	}
}

func TestResponseModelSharedResponsesAccumulator(t *testing.T) {
	// WebSocket turns and HTTP SSE use this same accumulator. A model-free
	// terminal must not erase the model declared before an interrupted stream.
	info := &relaycommon.RelayInfo{OriginModelName: "requested", ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "mapped"}}
	accumulator := service.NewResponsesUsageAccumulator(info)
	accumulator.Observe(&dto.ResponsesStreamResponse{Type: "response.created", Response: &dto.OpenAIResponsesResponse{Model: "returned"}}, nil)
	accumulator.Observe(&dto.ResponsesStreamResponse{Type: "response.failed", Response: &dto.OpenAIResponsesResponse{Usage: &dto.Usage{InputTokens: 2, OutputTokens: 3}}}, nil)
	assert.Equal(t, 5, accumulator.Finish().TotalTokens)
	require.NotNil(t, info.ResponseModel)
	assert.True(t, info.ResponseModel.Mismatch())
	assert.Equal(t, "returned", info.ResponseModel.ReturnedModel)
}

func TestResponseModelDoesNotRecordSynthesizedModel(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "requested", RelayFormat: types.RelayFormatOpenAI,
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "mapped"},
	}
	_, apiErr := openai.OaiResponsesToChatBufferedStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	})
	require.Nil(t, apiErr)
	assert.Nil(t, info.ResponseModel)
}

func TestChatCompletionOutputPreservesUsablePayloadsAndRejectsEmptyUsage(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		name, choices   string
		usable, blocked bool
	}{
		{name: "missing choices", choices: `null`},
		{name: "empty choices", choices: `[]`},
		{name: "missing message", choices: `[{}]`},
		{name: "empty text", choices: `[{"message":{"content":""}}]`},
		{name: "whitespace text", choices: `[{"message":{"content":" \n\t"}}]`},
		{name: "null text", choices: `[{"message":{"content":null}}]`},
		{name: "empty content blocks", choices: `[{"message":{"content":[{"type":"text","text":" "}]}}]`},
		{name: "reasoning only", choices: `[{"message":{"content":"","reasoning_content":"hidden thought","reasoning":"hidden thought"}}]`},
		{name: "reasoning block only", choices: `[{"message":{"content":[{"type":"reasoning","text":"hidden thought"}]}}]`},
		{name: "thought text block only", choices: `[{"message":{"content":[{"type":"text","text":"hidden thought","thought":true}]}}]`},
		{name: "invalid text block type", choices: `[{"message":{"content":[{"type":false,"text":"invalid"},{"type":null,"text":"invalid"}]}}]`},
		{name: "empty refusal and metadata", choices: `[{"message":{"refusal":" ","annotations":[{}],"audio":{},"images":[{}]},"finish_reason":"stop"}]`},
		{name: "audio metadata only", choices: `[{"message":{"content":null,"audio":{"id":"audio_1","expires_at":1796600000}}}]`},
		{name: "content filter without answer", blocked: true, choices: `[{"message":{"content":null},"finish_reason":"content_filter"}]`},
		{name: "incomplete tools", choices: `[{"message":{"tool_calls":[{"id":"call_1","function":{"arguments":"{}"}}],"function_call":{"arguments":"{}"}}}]`},
		{name: "tool without id or type", choices: `[{"message":{"tool_calls":[{"type":"function","function":{"name":"weather","arguments":"{}"}},{"id":"call_1","function":{"name":"weather","arguments":"{}"}}]}}]`},
		{name: "text", usable: true, choices: `[{"message":{"content":"answer"}}]`},
		{name: "text blocks", usable: true, choices: `[{"message":{"content":[{"type":"text","text":"answer"}]}}]`},
		{name: "text block without type", usable: true, choices: `[{"message":{"content":[{"text":"answer"}]}}]`},
		{name: "text block with empty type", usable: true, choices: `[{"message":{"content":[{"type":"","text":"answer"}]}}]`},
		{name: "output text blocks", usable: true, choices: `[{"message":{"content":[{"type":"output_text","text":"answer"}]}}]`},
		{name: "refusal", usable: true, choices: `[{"message":{"content":null,"refusal":"I cannot help with that."}}]`},
		{name: "refusal block", usable: true, choices: `[{"message":{"content":[{"type":"refusal","refusal":"I cannot help with that."}]}}]`},
		{name: "function tool", usable: true, choices: `[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"weather","arguments":"{}"}}]}}]`},
		{name: "custom tool", usable: true, choices: `[{"message":{"content":null,"tool_calls":[{"id":"call_1","type":"custom","custom":{"name":"grammar","input":""}}]}}]`},
		{name: "legacy function", usable: true, choices: `[{"message":{"content":null,"function_call":{"name":"weather","arguments":"{}"}}}]`},
		{name: "audio response", usable: true, choices: `[{"message":{"content":null,"audio":{"id":"audio_1","data":"YXVkaW8=","transcript":"hello"}}}]`},
		{name: "image content", usable: true, choices: `[{"message":{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,aW1hZ2U="}}]}}]`},
		{name: "provider images", usable: true, choices: `[{"message":{"content":null,"images":[{"type":"image_url","image_url":{"url":"https://example.invalid/result.png"}}]}}]`},
		{name: "inline image", usable: true, choices: `[{"message":{"content":[{"type":"image","inline_data":{"mime_type":"image/png","data":"aW1hZ2U="}}]}}]`},
		{name: "audio block", usable: true, choices: `[{"message":{"content":[{"type":"audio","data":"YXVkaW8="}]}}]`},
		{name: "video block", usable: true, choices: `[{"message":{"content":[{"type":"video_url","video_url":{"url":"https://example.invalid/result.mp4"}}]}}]`},
		{name: "file reference", usable: true, choices: `[{"message":{"content":[{"type":"file","file":{"file_id":"file_1"}}]}}]`},
		{name: "later choice", usable: true, choices: `[{"message":{"content":""}},{"message":{"content":"answer"}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"msg_fixture","model":"gemini-4-neon","choices":` + tc.choices + `,"usage":{"prompt_tokens":33113,"completion_tokens":1679,"total_tokens":34792,"completion_tokens_details":{"reasoning_tokens":1679}}}`
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatOpenAI, RelayMode: relayconstant.RelayModeChatCompletions,
				OriginModelName: "gemini-4-neon", ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-4-neon"},
			}
			usage, apiErr := openai.OpenaiHandler(c, info, &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)),
			})
			assert.Equal(t, tc.blocked, info.PerformanceBusinessRejection)
			if tc.blocked {
				assert.Equal(t, "openai_finish_reason=content_filter", common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
			}
			if tc.usable {
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, 33113, usage.PromptTokens)
				assert.Equal(t, 1679, usage.CompletionTokens)
				assert.Equal(t, body, recorder.Body.String(), "valid payload and usage must survive unchanged")
				return
			}
			require.NotNil(t, apiErr)
			assert.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
			assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			assert.True(t, types.IsSkipRetryError(apiErr))
			assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}, service.DecideRelayRetry(c, apiErr, 3))
			assert.Nil(t, usage, "empty output must not reach settlement")
			assert.False(t, c.Writer.Written(), "do not commit an upstream success before rejecting empty output")
			assert.Empty(t, recorder.Body.String(), "do not expose hidden reasoning as an answer")
		})
	}
}

type chatOutputBillingReservation struct {
	held, settlements, refunds int
}

func (s *chatOutputBillingReservation) Settle(int) error { s.settlements++; return nil }
func (s *chatOutputBillingReservation) Refund(*gin.Context) {
	s.refunds++
	s.held = 0
}
func (s *chatOutputBillingReservation) NeedsRefund() bool        { return s.held > 0 }
func (s *chatOutputBillingReservation) GetPreConsumedQuota() int { return s.held }
func (s *chatOutputBillingReservation) Reserve(quota int) error {
	s.held = max(s.held, quota)
	return nil
}
func (s *chatOutputBillingReservation) ReserveBeforeSubmit(quota int) error { return s.Reserve(quota) }

func TestChatCompletionOutputFailureRefundsWithoutSettlementOrReplay(t *testing.T) {
	require.NoError(t, i18n.Init())
	service.InitHttpClient()
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_fixture","choices":[{"message":{"content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":33113,"completion_tokens":1679,"total_tokens":34792}}`)
	}))
	t.Cleanup(upstream.Close)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeSub2API)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
	common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture-key")
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "gemini-4-neon")
	reservation := &chatOutputBillingReservation{held: 65750}
	info := &relaycommon.RelayInfo{
		Request:         &dto.GeneralOpenAIRequest{Model: "gemini-4-neon", Messages: []dto.Message{{Role: "user", Content: "hello"}}},
		OriginModelName: "gemini-4-neon", RelayFormat: types.RelayFormatOpenAI,
		RelayMode: relayconstant.RelayModeChatCompletions, RequestURLPath: c.Request.URL.Path, Billing: reservation,
	}
	apiErr := TextHelper(c, info)
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
	assert.Equal(t, "stop", service.DecideRelayRetry(c, apiErr, 3).Action)
	assert.Equal(t, int32(1), requests.Load())
	assert.Zero(t, reservation.settlements)
	assert.False(t, c.Writer.Written())
	assert.Same(t, apiErr, RefundFailedRequestBilling(c, info, apiErr))
	assert.Equal(t, 1, reservation.refunds, "use the controller's existing failure-refund hook")
	assert.Zero(t, reservation.held, "the original reservation must be released, not settled at nonzero usage")
}

const disabledSub2APIResponse = "\n⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.\n\nSubmit Appeal: https://antigravity.google.com/appeal\n"

func TestSub2APIServiceNoticeResponseClassification(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		name    string
		content string
		other   gin.H
		channel int
		model   string
		blocked bool
	}{
		{name: "known provider notice", content: disabledSub2APIResponse, blocked: true},
		{name: "normalized whitespace", content: strings.Join(strings.Fields(disabledSub2APIResponse), " "), blocked: true},
		{name: "ordinary answer", content: "The service is disabled when maintenance mode is enabled."},
		{name: "quoted explanation", content: "This notification means:\n" + disabledSub2APIResponse},
		{name: "notice followed by explanation", content: disabledSub2APIResponse + "Contact your administrator."},
		{name: "another provider", content: disabledSub2APIResponse, channel: constant.ChannelTypeOpenAI},
		{name: "another model", content: disabledSub2APIResponse, model: "gemini-4-neon"},
		{name: "ordinary refusal", other: gin.H{"refusal": "I cannot help with that."}},
		{name: "tool call", other: gin.H{"tool_calls": []any{gin.H{"id": "call_1", "type": "function", "function": gin.H{"name": "help", "arguments": "{}"}}}}},
		{name: "notice in tool context", content: disabledSub2APIResponse, other: gin.H{"tool_calls": []any{gin.H{"id": "call_1", "type": "function", "function": gin.H{"name": "help", "arguments": "{}"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.channel == 0 {
				tc.channel = constant.ChannelTypeSub2API
			}
			if tc.model == "" {
				tc.model = "gemini-4-carbon"
			}
			message := gin.H{"role": "assistant", "content": tc.content}
			for key, value := range tc.other {
				message[key] = value
			}
			body, err := common.Marshal(gin.H{"id": "msg_fixture", "model": tc.model, "choices": []any{gin.H{"message": message, "finish_reason": "stop"}}, "usage": gin.H{"prompt_tokens": 45673, "completion_tokens": 50, "total_tokens": 45723}})
			require.NoError(t, err)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, RelayMode: relayconstant.RelayModeChatCompletions, OriginModelName: tc.model,
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: tc.channel, UpstreamModelName: tc.model}}
			usage, apiErr := openai.OpenaiHandler(c, info, &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))})
			if tc.blocked {
				require.NotNil(t, apiErr)
				assert.Equal(t, types.ErrorCode("upstream_service_disabled"), apiErr.GetErrorCode())
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Nil(t, usage)
				assert.False(t, c.Writer.Written())
				return
			}
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 45673, usage.PromptTokens)
			assert.Equal(t, 50, usage.CompletionTokens)
			assert.Equal(t, string(body), recorder.Body.String())
		})
	}
}

func TestSub2APIServiceNoticeRefundsWithoutSettlementOrReplay(t *testing.T) {
	require.NoError(t, i18n.Init())
	service.InitHttpClient()
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "JSON", true: "SSE"}[stream], func(t *testing.T) {
			var requests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					for _, part := range strings.SplitAfter(disabledSub2APIResponse, " ") {
						frame, err := common.Marshal(gin.H{"choices": []any{gin.H{"index": 0, "delta": gin.H{"role": "assistant", "content": part}}}})
						require.NoError(t, err)
						_, _ = io.WriteString(w, "data: "+string(frame)+"\n\n")
					}
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":45673,\"completion_tokens\":50,\"total_tokens\":45723}}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				body, err := common.Marshal(gin.H{"id": "msg_fixture", "model": "gemini-4-carbon", "choices": []any{gin.H{"message": gin.H{"role": "assistant", "content": disabledSub2APIResponse}, "finish_reason": "stop"}}, "usage": gin.H{"prompt_tokens": 45673, "completion_tokens": 50, "total_tokens": 45723}})
				require.NoError(t, err)
				_, _ = w.Write(body)
			}))
			t.Cleanup(upstream.Close)
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeSub2API)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, upstream.URL)
			common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture-key")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "gemini-4-carbon")
			reservation := &chatOutputBillingReservation{held: 106416}
			info := &relaycommon.RelayInfo{
				Request:         &dto.GeneralOpenAIRequest{Model: "gemini-4-carbon", Stream: &stream, Messages: []dto.Message{{Role: "user", Content: "hello"}}},
				OriginModelName: "gemini-4-carbon", RelayFormat: types.RelayFormatOpenAI, IsStream: stream,
				RelayMode: relayconstant.RelayModeChatCompletions, RequestURLPath: c.Request.URL.Path, Billing: reservation,
			}
			apiErr := TextHelper(c, info)
			require.NotNil(t, apiErr)
			assert.Equal(t, types.ErrorCode("upstream_service_disabled"), apiErr.GetErrorCode())
			assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			assert.Equal(t, "stop", service.DecideRelayRetry(c, apiErr, 3).Action)
			assert.Equal(t, int32(1), requests.Load())
			assert.Zero(t, reservation.settlements)
			assert.NotContains(t, recorder.Body.String(), "Terms of Service")
			assert.NotContains(t, recorder.Body.String(), "[DONE]", "the handler must not announce success before the controller returns its error")
			assert.NotContains(t, apiErr.Error(), "appeal", "provider account notices must not be attributed to the user")
			assert.Same(t, apiErr, RefundFailedRequestBilling(c, info, apiErr))
			assert.Equal(t, 1, reservation.refunds)
			assert.Zero(t, reservation.held)
		})
	}
}

func TestSub2APIServiceNoticeStreamPreservesOtherOutput(t *testing.T) {
	require.NoError(t, i18n.Init())
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	characters := strings.Split(disabledSub2APIResponse, "")
	for _, tc := range []struct {
		name       string
		parts      []string
		extraDelta gin.H
		padding    string
		finish     bool
		done       bool
		blocked    bool
	}{
		{name: "notice split at every character", parts: characters, finish: true, done: true, blocked: true},
		{name: "notice with stop and EOF", parts: []string{disabledSub2APIResponse}, finish: true, blocked: true},
		{name: "ordinary answer", parts: []string{"A short ", "answer."}, finish: true, done: true},
		{name: "prefix then ordinary answer", parts: []string{"\n⚠ This service ", "is available again."}, finish: true, done: true},
		{name: "notice then explanation", parts: []string{disabledSub2APIResponse, "This is an example notification."}, finish: true, done: true},
		{name: "truncated prefix", parts: []string{"\n⚠ This service has been disabled"}},
		{name: "notice without terminal is unconfirmed", parts: []string{disabledSub2APIResponse}},
		{name: "tool after prefix", parts: []string{"\n⚠ This service "}, extraDelta: gin.H{"tool_calls": []any{gin.H{"index": 0, "id": "call_1", "type": "function", "function": gin.H{"name": "help", "arguments": "{}"}}}}, finish: true, done: true},
		{name: "ordinary refusal", extraDelta: gin.H{"refusal": "I cannot help with that."}, finish: true, done: true},
		{name: "bounded metadata buffering", padding: strings.Repeat("x", 64<<10), parts: []string{disabledSub2APIResponse}, finish: true, done: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstream strings.Builder
			appendFrame := func(frame gin.H) {
				data, err := common.Marshal(frame)
				require.NoError(t, err)
				upstream.WriteString("data: " + string(data) + "\n\n")
			}
			if tc.padding != "" {
				appendFrame(gin.H{"choices": []any{}, "system_fingerprint": tc.padding})
			}
			for _, part := range tc.parts {
				appendFrame(gin.H{"choices": []any{gin.H{"index": 0, "delta": gin.H{"role": "assistant", "content": part}}}})
			}
			if tc.extraDelta != nil {
				appendFrame(gin.H{"choices": []any{gin.H{"index": 0, "delta": tc.extraDelta}}})
			}
			if tc.finish {
				appendFrame(gin.H{"choices": []any{gin.H{"index": 0, "delta": gin.H{}, "finish_reason": "stop"}}})
			}
			appendFrame(gin.H{"choices": []any{}, "usage": gin.H{"prompt_tokens": 45673, "completion_tokens": 50, "total_tokens": 45723}})
			if tc.done {
				upstream.WriteString("data: [DONE]\n\n")
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, RelayMode: relayconstant.RelayModeChatCompletions,
				OriginModelName: "gemini-4-carbon", IsStream: true, ShouldIncludeUsage: true,
				ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeSub2API, UpstreamModelName: "gemini-4-carbon"}}
			usage, apiErr := openai.OaiStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(upstream.String()))})
			if tc.blocked {
				require.NotNil(t, apiErr)
				assert.Equal(t, types.ErrorCode("upstream_service_disabled"), apiErr.GetErrorCode())
				assert.True(t, info.StreamStatus.ResponseFailed())
				assert.Nil(t, usage)
				assert.Empty(t, recorder.Body.String())
				return
			}
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 45673, usage.PromptTokens)
			assert.Equal(t, 50, usage.CompletionTokens)
			var text strings.Builder
			for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || data == "[DONE]" {
					continue
				}
				var frame dto.ChatCompletionsStreamResponse
				require.NoError(t, common.UnmarshalJsonStr(data, &frame))
				for _, choice := range frame.Choices {
					text.WriteString(choice.Delta.GetContentString())
				}
			}
			assert.Equal(t, strings.Join(tc.parts, ""), text.String(), "release the original frames without dropping or duplicating content")
			if tc.extraDelta != nil {
				assert.Contains(t, recorder.Body.String(), "help")
			}
		})
	}
}
