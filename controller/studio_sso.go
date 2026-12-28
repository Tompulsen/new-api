package controller

import (
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Bind the native community grant to its exact callback. A legacy studio
// on the same host must not be able to exchange it, or vice versa.
func studioGrantAudience(origin, redirect string) string {
	if origin == "" {
		return ""
	}
	if origin == communitySSOOrigin() && redirect == origin+"/api/account/gateway/callback" {
		return redirect
	}
	if slices.Contains(ssoOrigins("STUDIO_SSO"), origin) && redirect == origin+"/api/new-api/community/callback" {
		return origin
	}
	return ""
}

func StudioSSOLaunch(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !middleware.IsAllowedSessionCookieOrigin(c.Request) {
		communitySSOError(c, 403, "invalid_request")
		return
	}
	var request struct {
		Subject string `json:"expected_subject"`
	}
	origin := communitySSOOrigin()
	if origin == "" || c.ShouldBindJSON(&request) != nil {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	identity, ok := middleware.GetSessionAuthIdentity(c)
	if !ok || identity.UserID <= 0 || request.Subject != strconv.Itoa(identity.UserID) || strings.HasPrefix(identity.SessionID, "pat:") {
		communitySSOError(c, 403, "account_mismatch")
		return
	}
	launch, err := model.CreateStudioLaunch(model.AuthSessionIdentity(identity), origin+"/api/account/gateway/callback")
	if err != nil {
		communitySSOError(c, 401, "login_required")
		return
	}
	c.JSON(200, gin.H{"success": true, "data": gin.H{"creation_origin": origin, "launch_id": launch}})
}

func StudioSSOAuthorize(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var request struct {
		LaunchID     string `json:"launch_id"`
		ClientID     string `json:"client_id"`
		RedirectURI  string `json:"redirect_uri"`
		ResponseType string `json:"response_type"`
		Scope        string `json:"scope"`
		State        string `json:"state"`
		Challenge    string `json:"code_challenge"`
		Method       string `json:"code_challenge_method"`
		Subject      string `json:"expected_subject"`
	}
	if c.ShouldBindJSON(&request) != nil {
		communitySSOError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	audience := studioGrantAudience(request.ClientID, request.RedirectURI)
	if audience == "" || request.ResponseType != "code" || request.Scope != "chat_session" || request.Method != "S256" || !communitySSOOpaque.MatchString(request.State) || !communitySSOOpaque.MatchString(request.Challenge) {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	expected, err := strconv.Atoi(request.Subject)
	identity, ok := middleware.GetSessionAuthIdentity(c)
	if err != nil || !ok || expected != identity.UserID || expected <= 0 || strings.HasPrefix(identity.SessionID, "pat:") {
		communitySSOError(c, 403, "account_mismatch")
		return
	}
	var code string
	if audience == request.RedirectURI {
		code, err = model.CreateStudioGrantFromLaunch(model.AuthSessionIdentity(identity), audience, request.Challenge, expected, request.LaunchID)
		if err != nil {
			communitySSOError(c, 400, "invalid_launch")
			return
		}
	} else {
		if request.LaunchID != "" {
			communitySSOError(c, 400, "invalid_request")
			return
		}
		code, err = model.CreateStudioGrant(model.AuthSessionIdentity(identity), audience, request.Challenge, expected)
	}
	if err != nil {
		communitySSOError(c, 401, "login_required")
		return
	}
	c.JSON(200, gin.H{"redirect_uri": request.RedirectURI + "?" + url.Values{"code": {code}, "state": {request.State}}.Encode()})
}

func StudioSSOToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/json" {
		communitySSOError(c, http.StatusUnsupportedMediaType, "invalid_request")
		return
	}
	// Exchanging a grant writes a browser cookie, including in insecure cookie mode.
	if !middleware.IsAllowedSessionCookieOrigin(c.Request) {
		communitySSOError(c, http.StatusForbidden, "invalid_request")
		return
	}
	var request struct {
		GrantType   string `json:"grant_type"`
		ClientID    string `json:"client_id"`
		RedirectURI string `json:"redirect_uri"`
		Code        string `json:"code"`
		Verifier    string `json:"code_verifier"`
		Subject     string `json:"expected_subject"`
	}
	if c.ShouldBindJSON(&request) != nil {
		communitySSOError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	audience := studioGrantAudience(request.ClientID, request.RedirectURI)
	if audience == "" || request.GrantType != "authorization_code" {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	expected, err := strconv.Atoi(request.Subject)
	if err != nil || expected <= 0 {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	bundle, user, err := service.ExchangeStudioLogin(request.Code, audience, request.Verifier, expected, c.ClientIP(), c.Request.UserAgent())
	if err != nil {
		communitySSOError(c, 400, "invalid_grant")
		return
	}
	service.WriteRefreshCookie(c, bundle.RefreshToken)
	data := authRotationData(bundle)
	data["user"] = gin.H{"id": user.Id, "username": user.Username, "display_name": user.DisplayName, "quota": user.Quota, "used_quota": user.UsedQuota, "request_count": user.RequestCount, "group": user.Group}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": data})
}
