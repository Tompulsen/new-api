package middleware

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

var communitySourceHeaders = []string{"X-Community-Client-IP", "X-Community-Timestamp", "X-Community-Nonce", "X-Community-Signature"}

// Install before IP limiters. The community can attest browser sources only on
// these account endpoints; ordinary clients retain the trusted-proxy policy.
func RegistrationSource() gin.HandlerFunc {
	return func(c *gin.Context) {
		path, method := c.Request.URL.EscapedPath(), c.Request.Method
		// The relay's timestamp, nonce and signature belong to CommunityWalletProof.
		// A registration-only client IP must still be rejected on this endpoint.
		if method == http.MethodPost && path == "/api/user/community-relay" && len(c.Request.Header.Values("X-Community-Client-IP")) == 0 {
			c.Next()
			return
		}
		bridgeAllowed := (method == http.MethodGet && (path == "/api/status" || path == "/api/verification")) ||
			(method == http.MethodPost && (path == "/api/user/register" || path == "/api/user/login" || path == "/api/user/login/select" || path == "/api/user/login/verify"))
		deviceNeeded := bridgeAllowed || strings.HasPrefix(path, "/api/oauth/") || strings.HasPrefix(path, "/api/user/login/") || strings.HasPrefix(path, "/api/user/passkey/login/")
		present := false
		for _, name := range communitySourceHeaders {
			present = present || len(c.Request.Header.Values(name)) > 0
		}
		reject := func(status int, code string) {
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatusJSON(status, gin.H{"success": false, "code": code, "message": "Account source verification failed; refresh and retry"})
		}
		cookie, _ := c.Cookie(common.RegistrationDeviceCookie)
		if present {
			if !bridgeAllowed || c.GetHeader("Content-Encoding") != "" || len(c.Request.URL.RawQuery) > 8192 || len(cookie) > 160 {
				reject(403, "REGISTRATION_SOURCE_AUTH_FAILED")
				return
			}
			for _, name := range communitySourceHeaders {
				if len(c.Request.Header.Values(name)) != 1 || c.GetHeader(name) == "" {
					reject(403, "REGISTRATION_SOURCE_AUTH_FAILED")
					return
				}
			}
			secret := os.Getenv("COMMUNITY_LOTTERY_SECRET")
			stamp, nonce, ip := c.GetHeader("X-Community-Timestamp"), c.GetHeader("X-Community-Nonce"), c.GetHeader("X-Community-Client-IP")
			seconds, err := strconv.ParseInt(stamp, 10, 64)
			now := time.Now().Unix()
			nonceBytes, nonceErr := hex.DecodeString(nonce)
			signature, signatureErr := hex.DecodeString(c.GetHeader("X-Community-Signature"))
			origin := c.GetHeader("Origin")
			normalizedOrigin, originErr := common.NormalizeOrigin(origin)
			if len(secret) < 32 || err != nil || strconv.FormatInt(seconds, 10) != stamp || seconds < now-60 || seconds > now+60 || len(ip) > 64 || model.NormalizeRegistrationIP(ip) == "" || nonceErr != nil || len(nonceBytes) != 16 || hex.EncodeToString(nonceBytes) != nonce || signatureErr != nil || len(signature) != sha256.Size || len(c.Request.Header.Values("Origin")) != 1 || len(origin) > 512 || originErr != nil || normalizedOrigin != origin {
				reject(403, "REGISTRATION_SOURCE_AUTH_FAILED")
				return
			}
			body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
			if err != nil {
				reject(413, "REGISTRATION_SOURCE_AUTH_FAILED")
				return
			}
			c.Request.Body = io.NopCloser(bytes.NewReader(body))
			digest := sha256.Sum256(body)
			canonical := strings.Join([]string{"community-account-source-v1", method, path, c.Request.URL.RawQuery, stamp, nonce, ip, cookie, origin, hex.EncodeToString(digest[:])}, "\n")
			expected := hmac.New(sha256.New, []byte(secret))
			_, _ = expected.Write([]byte(canonical))
			if !hmac.Equal(signature, expected.Sum(nil)) {
				reject(403, "REGISTRATION_SOURCE_AUTH_FAILED")
				return
			}
			if err := model.ClaimExternalAuthAssertion("community_account_source", nonce, time.Unix(seconds+120, 0)); err != nil {
				if errors.Is(err, model.ErrAuthFlowConsumed) || errors.Is(err, model.ErrAuthFlowInvalid) {
					reject(403, "REGISTRATION_SOURCE_AUTH_FAILED")
				} else {
					reject(503, "REGISTRATION_SOURCE_UNAVAILABLE")
				}
				return
			}
			c.Request.RemoteAddr = net.JoinHostPort(model.NormalizeRegistrationIP(ip), "0")
			for _, name := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "CF-Connecting-IP", "True-Client-IP", "X-Appengine-Remote-Addr"} {
				c.Request.Header.Del(name)
			}
			for _, name := range communitySourceHeaders {
				c.Request.Header.Del(name)
			}
		}
		if deviceNeeded {
			id, valid := common.ParseRegistrationDeviceToken(cookie)
			if !valid {
				id = uuid.NewString()
			}
			http.SetCookie(c.Writer, &http.Cookie{Name: common.RegistrationDeviceCookie, Value: common.RegistrationDeviceToken(id), Path: "/", MaxAge: 365 * 24 * 60 * 60, HttpOnly: true, Secure: common.SessionCookieSecure, SameSite: http.SameSiteLaxMode})
			c.Header("Cache-Control", "no-store")
			c.Header("Vary", "Cookie")
			ip := model.NormalizeRegistrationIP(c.ClientIP())
			if ip == "" && path == "/api/user/register" {
				reject(503, "REGISTRATION_SOURCE_UNAVAILABLE")
				return
			}
			if ip != "" {
				c.Set("registration_source", &model.RegistrationSource{DeviceID: id, IPAddress: ip})
			}
		}
		c.Next()
	}
}
