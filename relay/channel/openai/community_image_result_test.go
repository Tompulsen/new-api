package openai

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommunityImageResultValidation(t *testing.T) {
	require.NoError(t, i18n.Init())
	image := base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n\x1a\nfixture-image"))
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"public URL", `{"data":[{"url":"https://images.example/result.png?secret=private"}]}`, true},
		{"public custom port", `{"data":[{"url":"https://8.8.8.8:9443/result.png"}]}`, true},
		{"public IPv6", `{"data":[{"url":"https://[2606:4700:4700::1111]/a"}]}`, true},
		{"public mapped IPv6", `{"data":[{"url":"https://[::ffff:8.8.8.8]/a"}]}`, true},
		{"private IPv4", `{"data":[{"url":"http://192.168.1.4/result.png?secret=private"}]}`, false},
		{"private mapped IPv6", `{"data":[{"url":"http://[::ffff:127.0.0.1]/a"}]}`, false},
		{"IPv6 loopback", `{"data":[{"url":"http://[::1]/a"}]}`, false},
		{"IPv6 multicast", `{"data":[{"url":"http://[ff02::1]/a"}]}`, false},
		{"reserved IP", `{"data":[{"url":"http://198.18.0.1/a"}]}`, false},
		{"credentials", `{"data":[{"url":"https://user:secret@images.example/a"}]}`, false},
		{"wrong scheme", `{"data":[{"url":"file:///data/a.png"}]}`, false},
		{"invalid port", `{"data":[{"url":"https://images.example:65536/a"}]}`, false},
		{"zero port", `{"data":[{"url":"https://images.example:0/a"}]}`, false},
		{"inline wins over bad URL", `{"data":[{"b64_json":"` + image + `","url":"http://127.0.0.1/a"}]}`, true},
		{"invalid inline falls back", `{"data":[{"b64_json":"%%%","url":"https://images.example/a"}]}`, true},
		{"invalid inline", `{"data":[{"b64_json":"%%%"}]}`, false},
		{"non-image inline", `{"data":[{"b64_json":"aGVsbG8="}]}`, false},
		{"truncated inline", `{"data":[{"b64_json":"` + image[:len(image)-1] + `"}]}`, false},
		{"too many images", `{"data":[` + strings.Repeat(`{"url":"https://images.example/a"},`, 10) + `{"url":"https://images.example/a"}]}`, false},
		{"no images", `{"data":[]}`, false},
		{"prompt only", `{"data":[{"revised_prompt":"private"}]}`, false},
		{"invalid item", `{"data":["private"]}`, false},
		{"batch rejects atomically", `{"data":[{"b64_json":"` + image + `"},{"url":"http://10.0.0.1/a"}]}`, false},
		{"object data", `{"data":{"b64_json":"` + image + `"}}`, true},
		{"URL extension", `{"image_urls":["https://images.example/a"]}`, true},
		{"bad URL extension", `{"image_urls":["http://169.254.169.254/a"]}`, false},
		{"invalid extension type", `{"image_urls":null}`, false},
		{"inline supersedes duplicate URL extension", `{"data":[{"b64_json":"` + image + `","url":"http://10.0.0.1/a"}],"image_urls":["http://10.0.0.1/a"]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, recorder, response, info := newImageTestContext(t, tc.body, "application/json", false)
			ctx.Set(common.CommunityWalletUserKey, 3530)
			info.UserId = 3530
			usage, apiErr := OpenaiImageHandler(ctx, info, response)
			if tc.valid {
				require.Nil(t, apiErr)
				require.NotNil(t, usage)
				assert.Equal(t, tc.body, recorder.Body.String())
			} else {
				require.NotNil(t, apiErr)
				assert.Nil(t, usage)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Equal(t, 502, apiErr.StatusCode)
				assert.Equal(t, "upstream_image_result_invalid", string(apiErr.GetErrorCode()))
				assert.Empty(t, recorder.Body.String())
				assert.Nil(t, info.BillingImageCount)
				assert.NotContains(t, apiErr.Error(), "private")
			}
		})
	}
}

func TestCommunityInlineImageValidatesAcrossBlocks(t *testing.T) {
	prefix := []byte("\x89PNG\r\n\x1a\n")
	for _, length := range []int{12287, 12288, 12289, 24578} {
		image := make([]byte, length)
		copy(image, prefix)
		encoded := base64.StdEncoding.EncodeToString(image)
		require.True(t, validCommunityInlineImage(encoded))
		assert.False(t, validCommunityInlineImage(encoded[:len(encoded)-1]+"!"))
		assert.False(t, validCommunityInlineImage(encoded[:16]+"\r\n\r\n"+encoded[16:]))
	}
	first := base64.StdEncoding.EncodeToString(append(prefix, make([]byte, 12287-len(prefix))...))
	assert.False(t, validCommunityInlineImage(first+"AAAA"), "padding in an intermediate block")
}

func TestCommunityImageResultDoesNotTrustCallerHeaders(t *testing.T) {
	ctx, recorder, response, info := newImageTestContext(t, `{"data":[{"url":"http://127.0.0.1/a"}]}`, "application/json", false)
	ctx.Request.Header.Set("X-Community-User", "3530")
	info.UserId = 3530
	_, apiErr := OpenaiImageHandler(ctx, info, response)
	require.Nil(t, apiErr)
	assert.NotEmpty(t, recorder.Body.String(), "ordinary caller behavior is unchanged")
	ctx, recorder, response, info = newImageTestContext(t, `{"data":[{"url":"http://127.0.0.1/a"}]}`, "application/json", false)
	ctx.Set(common.CommunityWalletUserKey, 3530)
	info.UserId = 3531
	_, apiErr = OpenaiImageHandler(ctx, info, response)
	require.Nil(t, apiErr)
	assert.NotEmpty(t, recorder.Body.String(), "a different identity must not opt into community handling")
}
