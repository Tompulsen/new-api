package types

import "testing"

func TestContentPolicyRelay(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		code    any
		blocked bool
	}{
		{"content_policy", float64(451), true},
		{"content_policy", nil, true},
		{"upstream_error", "content_policy", true},
		{"upstream_error", "content_filter", true},
		{"upstream_error", float64(451), false},
	} {
		err := WithOpenAIError(OpenAIError{Type: tc.kind, Code: tc.code, Message: "private"}, 451)
		code := string(err.GetErrorCode())
		if (PublicErrorCode(code) == ErrorCodePromptBlocked) != tc.blocked || IsSkipRetryError(err) != tc.blocked {
			t.Errorf("%+v: code %s, skip retry %v", tc, code, IsSkipRetryError(err))
		}
		if err.ToOpenAIError().Code != tc.code || err.ToOpenAIError().Message != "private" {
			t.Error("upstream diagnosis changed")
		}
	}
}
