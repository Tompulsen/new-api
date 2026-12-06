package openai

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// This provider returns its account suspension as a successful assistant reply.
// Match only its complete known notice; ordinary refusals and quotations stay billable.
const sub2APIServiceNotice = "⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product. Submit Appeal: https://antigravity.google.com/appeal"

func checksSub2APIServiceNotice(info *relaycommon.RelayInfo) bool {
	return info != nil && info.ChannelMeta != nil && info.ChannelType == constant.ChannelTypeSub2API &&
		info.UpstreamModelName == "gemini-4-carbon" && info.RelayMode == relayconstant.RelayModeChatCompletions
}

func sub2APIPlainNoticeText(message ojson.Result) (string, bool) {
	if !message.IsObject() {
		return "", false
	}
	plain := true
	message.ForEach(func(key, value ojson.Result) bool {
		switch key.Str {
		case "role":
			plain = value.Str == "" || value.Str == "assistant"
		case "content":
			plain = value.Type == ojson.String || value.Type == ojson.Null
		default:
			plain = value.Type == ojson.Null || value.Type == ojson.String && value.Str == "" || value.Raw == "[]" || value.Raw == "{}"
		}
		return plain
	})
	return message.Get("content").Str, plain
}

func isSub2APIServiceNotice(info *relaycommon.RelayInfo, body []byte) bool {
	if !checksSub2APIServiceNotice(info) {
		return false
	}
	choices := ojson.GetBytesNoCopy(body, "choices").Array()
	if len(choices) != 1 {
		return false
	}
	text, plain := sub2APIPlainNoticeText(choices[0].Get("message"))
	return plain && strings.Join(strings.Fields(text), " ") == sub2APIServiceNotice
}

func sub2APIServiceNoticeError(c *gin.Context) *types.NewAPIError {
	common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "sub2api_service_disabled_notice")
	return types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamServiceDisabled)),
		"upstream_service_disabled", http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

// Hold only a possible notice prefix. A normal answer diverges immediately and
// keeps the original stream; the byte cap also bounds empty/metadata-only frames.
type sub2APIServiceNoticeStream struct {
	frames   []string
	text     string
	bytes    int
	finished bool
}

func (s *sub2APIServiceNoticeStream) hold(data string) bool {
	if s.bytes+len(data) > 64<<10 || !ojson.Valid(data) {
		return false
	}
	root := ojson.Get(data, "@this")
	if !root.IsObject() || root.Get("error").Exists() && root.Get("error").Type != ojson.Null {
		return false
	}
	choices := root.Get("choices").Array()
	if len(choices) > 1 {
		return false
	}
	if len(choices) == 1 {
		choice := choices[0]
		if choice.Get("index").Int() != 0 {
			return false
		}
		text, plain := sub2APIPlainNoticeText(choice.Get("delta"))
		if !plain || len(s.text)+len(text) > len(sub2APIServiceNotice)*4 {
			return false
		}
		s.text += text
		if !strings.HasPrefix(sub2APIServiceNotice, strings.Join(strings.Fields(s.text), " ")) {
			return false
		}
		if finish := choice.Get("finish_reason").Str; finish != "" {
			if finish != "stop" {
				return false
			}
			s.finished = true
		}
	}
	s.frames = append(s.frames, data)
	s.bytes += len(data)
	return true
}

func (s *sub2APIServiceNoticeStream) complete(status *relaycommon.StreamStatus) bool {
	return status != nil && !status.HasErrors() &&
		(status.EndReason == relaycommon.StreamEndReasonDone || s.finished && status.EndReason == relaycommon.StreamEndReasonEOF) &&
		strings.Join(strings.Fields(s.text), " ") == sub2APIServiceNotice
}
