package middleware

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
)

type turnstileCheckResponse struct {
	Success    bool     `json:"success"`
	Hostname   string   `json:"hostname"`
	Action     string   `json:"action"`
	ErrorCodes []string `json:"error-codes"`
}

var turnstileReplayLimiter common.InMemoryRateLimiter
var errTurnstileUnavailable = errors.New("turnstile verification unavailable")
var turnstileClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// VerifyTurnstile consumes a token for a server-selected action and set of hosts.
// Only legacy routes without an action accept unbound tokens. An error means the
// service could not decide; callers must never treat that as a successful check.
func VerifyTurnstile(ctx context.Context, secret, token, remoteIP, action string, hosts ...string) (bool, error) {
	if len(token) > 2048 || strings.TrimSpace(token) == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	form := url.Values{"secret": {secret}, "response": {token}}
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://challenges.cloudflare.com/turnstile/v0/siteverify", strings.NewReader(form.Encode()))
	if err != nil {
		return false, errTurnstileUnavailable
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rawRes, err := turnstileClient.Do(request)
	if err != nil {
		common.SysLog("Turnstile validation request failed")
		return false, errTurnstileUnavailable
	}
	defer rawRes.Body.Close()
	var res turnstileCheckResponse
	body, err := io.ReadAll(io.LimitReader(rawRes.Body, 16*1024+1))
	if err != nil || len(body) > 16*1024 || rawRes.StatusCode != http.StatusOK || common.Unmarshal(body, &res) != nil {
		return false, errTurnstileUnavailable
	}
	if !res.Success || len(res.ErrorCodes) > 0 {
		if slices.Contains(res.ErrorCodes, "invalid-input-response") || slices.Contains(res.ErrorCodes, "timeout-or-duplicate") {
			return false, nil
		}
		return false, errTurnstileUnavailable
	}
	if action == "" {
		return true, nil
	}
	if res.Action != action || res.Hostname == "" || !slices.ContainsFunc(hosts, func(host string) bool { return strings.EqualFold(res.Hostname, host) }) {
		return false, nil
	}
	// Keep consumption atomic across nodes even while Cloudflare redemption state converges.
	key := fmt.Sprintf("turnstile:used:%x", sha256.Sum256([]byte(token)))
	if !common.RedisEnabled {
		turnstileReplayLimiter.Init(5 * time.Minute)
		return turnstileReplayLimiter.Request(key, 1, 300), nil
	}
	if common.RDB == nil {
		return false, errTurnstileUnavailable
	}
	replayCtx, replayCancel := context.WithTimeout(ctx, 3*time.Second)
	defer replayCancel()
	accepted, err := common.RDB.SetNX(replayCtx, key, "1", 5*time.Minute).Result()
	if err != nil {
		common.SysLog("Turnstile replay storage is unavailable")
		return false, errTurnstileUnavailable
	}
	return accepted, nil
}

func TurnstileCheck(actions ...string) gin.HandlerFunc {
	expectedAction := ""
	if len(actions) > 0 {
		expectedAction = actions[0]
	}
	return func(c *gin.Context) {
		common.OptionMapRWMutex.RLock()
		enabled, secret, address := common.TurnstileCheckEnabled, common.TurnstileSecretKey, system_setting.ServerAddress
		common.OptionMapRWMutex.RUnlock()
		if !enabled {
			c.Next()
			return
		}
		response := c.Query("turnstile")
		if response == "" {
			common.ApiErrorT(c, "Turnstile token is empty")
			c.Abort()
			return
		}
		var hosts []string
		if expectedAction != "" {
			trustedURL, err := url.Parse(address)
			if err != nil || (trustedURL.Scheme != "https" && trustedURL.Scheme != "http") || trustedURL.Hostname() == "" || trustedURL.User != nil {
				common.ApiErrorT(c, "Turnstile verification failed, please refresh and try again!")
				c.Abort()
				return
			}
			host := strings.ToLower(trustedURL.Hostname())
			hosts = []string{host, "www." + strings.TrimPrefix(host, "www.")}
		}
		if accepted, err := VerifyTurnstile(c.Request.Context(), secret, response, c.ClientIP(), expectedAction, hosts...); err != nil || !accepted {
			common.ApiErrorT(c, "Turnstile verification failed, please refresh and try again!")
			c.Abort()
			return
		}
		c.Next()
	}
}
