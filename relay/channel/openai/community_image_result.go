package openai

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// The delivery worker accepts at most ten results, independently of request billing limits.
const MaxCommunityImageResults = 10

// Reject unusable community results before output and settlement. The normal
// request-failure hook then releases the original reservation without regenerating.
func communityImageResultCount(c *gin.Context, info *relaycommon.RelayInfo, body []byte) (int, *types.NewAPIError) {
	userID := c.GetInt(common.CommunityWalletUserKey)
	if userID <= 0 || info == nil || userID != info.UserId {
		return 0, nil
	}
	count, reason, host := validateCommunityImageResult(body)
	if reason == "" {
		return count, nil
	}
	return 0, RejectCommunityImageResult(c, reason, host)
}

// RejectCommunityImageResult releases the reservation via the normal failure path.
func RejectCommunityImageResult(c *gin.Context, reason, host string) *types.NewAPIError {
	common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "upstream_image_result_invalid")
	logger.LogWarn(c, fmt.Sprintf("Community image result rejected before settlement: reason=%s host=%q", reason, host))
	_, message := i18n.PublicError(c, http.StatusBadGateway, "upstream_image_result_invalid")
	return types.NewOpenAIError(fmt.Errorf("%s", message),
		"upstream_image_result_invalid", http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

// CommunityImageSourceFailure checks a single source without fetching it.
func CommunityImageSourceFailure(value string, inline bool) (string, string) {
	if !inline {
		return communityImageURLFailure(value)
	}
	if !validCommunityInlineImage(value) {
		return "invalid_image_base64", ""
	}
	return "", ""
}

func validateCommunityImageResult(body []byte) (int, string, string) {
	data := ojson.GetBytesNoCopy(body, "data")
	var items []ojson.Result
	if data.IsObject() {
		items = []ojson.Result{data}
	} else if data.IsArray() {
		items = data.Array()
	} else if data.Exists() && data.Type != ojson.Null {
		return 0, "invalid_image_data", ""
	}
	if len(items) > MaxCommunityImageResults {
		return 0, "image_count_exceeded", ""
	}
	seen := make(map[string]bool)
	count := 0
	for _, item := range items {
		if !item.IsObject() {
			return 0, "invalid_image_item", ""
		}
		source := item.Get("url")
		if source.Type == ojson.String {
			seen[source.Str] = true
		}
		inline := item.Get("b64_json")
		if inline.Type == ojson.String && validCommunityInlineImage(inline.Str) {
			count++
			continue
		}
		if inline.Exists() && inline.Type != ojson.Null && inline.Type != ojson.String {
			return 0, "invalid_image_base64", ""
		}
		if source.Type != ojson.String || source.Str == "" {
			return 0, "missing_usable_image", ""
		}
		if reason, host := communityImageURLFailure(source.Str); reason != "" {
			return 0, reason, host
		}
		count++
	}
	// Some compatible providers add URL-only results outside the standard data.
	urls := ojson.GetBytesNoCopy(body, "image_urls")
	if urls.Exists() {
		if !urls.IsArray() || len(urls.Array()) > MaxCommunityImageResults {
			return 0, "invalid_image_urls", ""
		}
		for _, source := range urls.Array() {
			if source.Type != ojson.String || source.Str == "" {
				return 0, "invalid_image_url", ""
			}
			if seen[source.Str] {
				continue
			}
			if reason, host := communityImageURLFailure(source.Str); reason != "" {
				return 0, reason, host
			}
			seen[source.Str] = true
			count++
		}
	}
	if count == 0 || count > MaxCommunityImageResults {
		return 0, "invalid_image_count", ""
	}
	return count, "", ""
}

func communityImageURLFailure(raw string) (string, string) {
	if len(raw) > 16384 || strings.IndexFunc(raw, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return "invalid_image_url", ""
	}
	target, err := url.Parse(raw)
	if err != nil || target.Hostname() == "" || target.User != nil || (target.Scheme != "http" && target.Scheme != "https") {
		return "invalid_image_url", ""
	}
	host := target.Hostname()
	if len(host) > 253 || strings.ContainsAny(host, "%\\") {
		return "invalid_image_host", ""
	}
	if port := target.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return "invalid_image_port", host
		}
	}
	// DNS and redirects remain checked by the image worker's protected egress.
	// Do not use global fetch settings, which may permit provider-internal APIs.
	policy := common.SSRFProtection{}
	if address := net.ParseIP(host); address != nil && !policy.IsIPAccessAllowed(address) {
		return "blocked_image_destination", host
	}
	return "", ""
}

func validCommunityInlineImage(value string) bool {
	const maximum = 64 << 20
	if value == "" || len(value)%4 != 0 || len(value) > base64.StdEncoding.EncodedLen(maximum) ||
		strings.IndexByte(value, '\r') >= 0 || strings.IndexByte(value, '\n') >= 0 {
		return false
	}
	// Input is already buffered and newline-free. Decode complete base64
	// quanta directly, requiring full blocks until the final padding.
	const block = 16 << 10
	var scratch [block / 4 * 3]byte
	total := 0
	for len(value) > 0 {
		size := min(len(value), block)
		n, err := base64.StdEncoding.Decode(scratch[:], common.StringToByteSlice(value[:size]))
		if err != nil || (len(value) > block && n != len(scratch)) {
			return false
		}
		if total == 0 {
			header := scratch[:n]
			if !bytes.HasPrefix(header, []byte("\x89PNG\r\n\x1a\n")) && !bytes.HasPrefix(header, []byte("\xff\xd8\xff")) &&
				!bytes.HasPrefix(header, []byte("GIF87a")) && !bytes.HasPrefix(header, []byte("GIF89a")) &&
				!(len(header) >= 12 && string(header[:4]) == "RIFF" && string(header[8:12]) == "WEBP") {
				return false
			}
		}
		total += n
		value = value[size:]
	}
	return total <= maximum
}
