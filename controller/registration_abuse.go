package controller

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func registrationSourceFromContext(c *gin.Context) *model.RegistrationSource {
	value, _ := c.Get("registration_source")
	source, _ := value.(*model.RegistrationSource)
	return source
}

func writeRegistrationAbuseError(c *gin.Context, err error) bool {
	var denied *model.RegistrationAbuseError
	if !errors.As(err, &denied) {
		return false
	}
	status := http.StatusForbidden
	if denied.Code == "WELFARE_REVIEW_REQUIRED" {
		status = http.StatusConflict
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(status, gin.H{"success": false, "code": denied.Code, "message": denied.Reason})
	return true
}

func authorizeCommunityAbuseRequest(c *gin.Context) (string, bool) {
	c.Header("Cache-Control", "no-store")
	origin, secret := communitySSOOrigin(), os.Getenv("COMMUNITY_LOTTERY_SECRET")
	if origin == "" || len(secret) < 32 {
		communitySSOError(c, 503, "abuse_protection_unavailable")
		return "", false
	}
	want, got := sha256.Sum256([]byte("Bearer "+secret)), sha256.Sum256([]byte(c.GetHeader("Authorization")))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		communitySSOError(c, 401, "invalid_abuse_credential")
		return "", false
	}
	return origin, true
}

func abusePositiveID(value string) (int, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return int(id), err == nil && id > 0 && id <= common.MaxWalletQuota && strconv.FormatInt(id, 10) == value
}

func abuseAdminAllowed(c *gin.Context, actor int) bool {
	var user model.User
	if actor <= 0 || model.DB.Select("id", "role", "status").First(&user, "id = ?", actor).Error != nil || user.Status != common.UserStatusEnabled || user.Role < common.RoleAdminUser {
		c.JSON(403, gin.H{"success": false, "code": "ABUSE_ADMIN_REQUIRED", "message": "Administrator access is required"})
		return false
	}
	return true
}

func abuseQuery(c *gin.Context, allowed []string) (url.Values, bool) {
	if len(c.Request.URL.RawQuery) > 2048 {
		communitySSOError(c, 400, "invalid_request")
		return nil, false
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		communitySSOError(c, 400, "invalid_request")
		return nil, false
	}
	for key, values := range query {
		found := false
		for _, name := range allowed {
			found = found || key == name
		}
		if !found || len(values) != 1 {
			communitySSOError(c, 400, "invalid_request")
			return nil, false
		}
	}
	return query, true
}

func CommunityAbuseEligibility(c *gin.Context) {
	origin, ok := authorizeCommunityAbuseRequest(c)
	if !ok {
		return
	}
	query, ok := abuseQuery(c, []string{"client_id", "user_id", "scope", "period"})
	if !ok {
		return
	}
	userID, valid := abusePositiveID(query.Get("user_id"))
	if !valid || query.Get("client_id") != origin || !model.ValidateWelfareScope(query.Get("scope"), query.Get("period")) {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	decision, err := model.CheckWelfareEligibility(userID, query.Get("scope"), query.Get("period"))
	if err != nil {
		writeCommunityAbuseFailure(c, err)
		return
	}
	c.JSON(200, gin.H{"client_id": origin, "user_id": userID, "scope": query.Get("scope"), "period": query.Get("period"), "allowed": decision.Allowed, "code": decision.Code, "reason": decision.Reason, "automatic": decision.Automatic})
}

func CommunityAbuseSources(c *gin.Context) {
	origin, ok := authorizeCommunityAbuseRequest(c)
	if !ok {
		return
	}
	query, ok := abuseQuery(c, []string{"client_id", "actor_id", "kind", "query", "page"})
	if !ok {
		return
	}
	actor, valid := abusePositiveID(query.Get("actor_id"))
	if !valid || query.Get("client_id") != origin {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	if !abuseAdminAllowed(c, actor) {
		return
	}
	page := 1
	if raw := query.Get("page"); raw != "" {
		var err error
		page, err = strconv.Atoi(raw)
		if err != nil || strconv.Itoa(page) != raw {
			communitySSOError(c, 400, "invalid_request")
			return
		}
	}
	view, err := model.ListRegistrationSources(query.Get("kind"), query.Get("query"), page)
	if err != nil {
		writeCommunityAbuseFailure(c, err)
		return
	}
	c.JSON(200, view)
}

func CommunityAbusePolicy(c *gin.Context) {
	origin, ok := authorizeCommunityAbuseRequest(c)
	if !ok {
		return
	}
	var request struct {
		ClientID string `json:"client_id"`
		ActorID  int    `json:"actor_id"`
		Kind     string `json:"kind"`
		Key      string `json:"key"`
		Action   string `json:"action"`
		Reason   string `json:"reason"`
		Version  *int64 `json:"version"`
	}
	if !strings.HasPrefix(c.GetHeader("Content-Type"), "application/json") || common.DecodeJsonBody(c.Request.Body, &request) != nil || request.ClientID != origin || request.Version == nil {
		communitySSOError(c, 400, "invalid_request")
		return
	}
	if !abuseAdminAllowed(c, request.ActorID) {
		return
	}
	item, err := model.UpdateRegistrationPolicy(request.ActorID, request.Kind, request.Key, request.Action, request.Reason, *request.Version)
	if err != nil {
		writeCommunityAbuseFailure(c, err)
		return
	}
	c.JSON(200, gin.H{"updated": true, "item": item})
}

func writeCommunityAbuseFailure(c *gin.Context, err error) {
	status, code := 503, "ABUSE_PROTECTION_UNAVAILABLE"
	if errors.Is(err, model.ErrInvalidAbuseRequest) {
		status, code = 400, "ABUSE_INVALID_REQUEST"
	}
	if errors.Is(err, model.ErrAbusePolicyConflict) {
		status, code = 409, "ABUSE_POLICY_CONFLICT"
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		status, code = 404, "ABUSE_ACCOUNT_NOT_FOUND"
	}
	c.JSON(status, gin.H{"success": false, "code": code, "message": "Registration protection request could not be completed"})
}
