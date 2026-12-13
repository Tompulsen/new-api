package middleware

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func setupDashboardAuthMiddlewareTest(t *testing.T) {
	setupDashboardAuthDatabase(t, sqlite.Open(":memory:"))
}

func setupDashboardAuthDatabase(t *testing.T, driver gorm.Dialector) {
	t.Helper()
	previousDB := model.DB
	previousLogDB := model.LOG_DB
	previousType := common.MainDatabaseType()
	previousRedis := common.RedisEnabled
	previousSecret := common.SessionSecret
	db, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.AuditLog{}, &model.UserAccessToken{}, &model.Option{}))
	model.DB = db
	model.LOG_DB = db
	common.SetMainDatabaseType(common.DatabaseType(driver.Name()))
	common.RedisEnabled = false
	common.SessionSecret = "middleware-auth-test-secret"
	require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))
	t.Cleanup(func() {
		model.DB = previousDB
		model.LOG_DB = previousLogDB
		common.SetMainDatabaseType(previousType)
		common.RedisEnabled = previousRedis
		common.SessionSecret = previousSecret
	})
}

func issueExpiredDashboardAccessToken(t *testing.T, identity service.AuthIdentity) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss":       "new-api",
		"aud":       []string{"new-api-dashboard"},
		"sub":       fmt.Sprintf("%d", identity.UserID),
		"token_use": "access",
		"sid":       identity.SessionID,
		"uv":        identity.UserAuthVersion,
		"sv":        identity.SessionVersion,
		"exp":       time.Now().Add(-time.Minute).Unix(),
		"nbf":       time.Now().Add(-2 * time.Minute).Unix(),
		"iat":       time.Now().Add(-2 * time.Minute).Unix(),
	}
	mac := hmac.New(sha256.New, []byte(common.SessionSecret))
	_, err := mac.Write([]byte("new-api/auth/access/v1"))
	require.NoError(t, err)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(mac.Sum(nil))
	require.NoError(t, err)
	return token
}

func tamperDashboardToken(token string) string {
	tamperAt := len(token) - 2
	replacement := "x"
	if token[tamperAt] == 'x' {
		replacement = "y"
	}
	return token[:tamperAt] + replacement + token[tamperAt+1:]
}

func createMiddlewarePATUser(t *testing.T, username, token string) *model.User {
	t.Helper()
	user := &model.User{
		Username: username, Password: "password-placeholder", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AccessToken: &token, AuthVersion: 1,
		AffCode: "middleware-aff-" + username,
	}
	require.NoError(t, model.DB.Create(user).Error)
	return user
}

// Read-only API key routes (/api/usage/token, /api/log/token) are called by
// scripts, not the web console, so their errors are translated by the backend
// in the language the request asks for.
func TestTokenAuthReadOnlyTranslatesErrors(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		acceptLanguage string
		want           string
	}{
		{"zh-CN", "未提供令牌"},
		{"en-US", "Token not provided"},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/log/token", nil)
		c.Request.Header.Set("Accept-Language", tc.acceptLanguage)
		TokenAuthReadOnly()(c)
		assert.True(t, c.IsAborted(), tc.acceptLanguage)
		assert.Equal(t, http.StatusUnauthorized, recorder.Code, tc.acceptLanguage)
		assert.JSONEq(t, `{"success":false,"message":"`+tc.want+`"}`, recorder.Body.String(), tc.acceptLanguage)
	}
}

func TestUserAuthAllowsOpaqueDottedPAT(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	user := createMiddlewarePATUser(t, "dotted-pat-user", "opaque.key.with-dots")
	router := gin.New()
	router.GET("/protected", UserAuth(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"id": c.GetInt("id")})
	})
	request := httptest.NewRequest(http.MethodGet, "/protected", nil)
	request.Header.Set("Authorization", "Bearer opaque.key.with-dots")
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	assert.Equal(t, http.StatusOK, response.Code)
	var body struct {
		ID int `json:"id"`
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal(t, user.Id, body.ID)
}

func TestUserAuthNeverFallsBackForRecognizedInvalidInternalJWT(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	identity := service.AuthIdentity{UserID: 42, SessionID: "session-42", UserAuthVersion: 1, SessionVersion: 1}
	token, _, err := service.IssueAccessToken(identity)
	require.NoError(t, err)
	tampered := tamperDashboardToken(token)
	createMiddlewarePATUser(t, "jwt-fallback-user", tampered)
	router := gin.New()
	router.GET("/protected", UserAuth(), func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodGet, "/protected", nil)
	request.Header.Set("Authorization", "Bearer "+tampered)
	response := httptest.NewRecorder()

	router.ServeHTTP(response, request)

	assert.Equal(t, http.StatusUnauthorized, response.Code)
	assert.Contains(t, response.Body.String(), "AUTH_UNAUTHORIZED")
}

func TestDashboardAuthRejectsRedisRoleTampering(t *testing.T) {
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		t.Run(fmt.Sprintf("role_%d", role), func(t *testing.T) {
			setupDashboardAuthMiddlewareTest(t)
			gin.SetMode(gin.TestMode)
			_, redisClient := useRateLimitMiniRedis(t)
			legacy := "cache-integrity-legacy"
			user := createMiddlewarePATUser(t, "cache-integrity", legacy)
			require.NoError(t, model.DB.Model(user).Update("role", role).Error)
			bundle, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "cache-integrity-test")
			require.NoError(t, err)
			pat, _ := createMiddlewareScopedToken(t, user.Id, 0, "profile:read", "user:read")

			router := gin.New()
			router.GET("/api/perf-metrics", RootAuth(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
			router.GET("/api/user/", AdminAuth(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
			showIdentity := func(c *gin.Context) {
				c.JSON(http.StatusOK, gin.H{"id": c.GetInt("id"), "role": c.GetInt("role")})
			}
			router.GET("/api/user/self", UserAuth(), showIdentity)
			router.GET("/api/pricing", TryUserAuth(), showIdentity)
			rootStatus, adminStatus := http.StatusForbidden, http.StatusForbidden
			if role == common.RoleRootUser {
				rootStatus = http.StatusNoContent
			}
			if role >= common.RoleAdminUser {
				adminStatus = http.StatusNoContent
			}
			for _, credential := range []struct{ name, raw string }{
				{name: "login JWT", raw: bundle.AccessToken},
				{name: "scoped PAT", raw: pat},
				{name: "legacy token", raw: legacy},
			} {
				t.Run(credential.name, func(t *testing.T) {
					cacheKey := fmt.Sprintf("user:%d", user.Id)
					require.NoError(t, redisClient.HSet(t.Context(), cacheKey, "Role", role).Err())
					response := middlewareBearerRequest(router, "/api/perf-metrics", credential.raw)
					require.Equal(t, rootStatus, response.Code, response.Body.String())
					response = middlewareBearerRequest(router, "/api/user/", credential.raw)
					require.Equal(t, adminStatus, response.Code, response.Body.String())

					require.NoError(t, redisClient.HSet(t.Context(), cacheKey, "Role", common.RoleRootUser).Err())
					response = middlewareBearerRequest(router, "/api/perf-metrics", credential.raw)
					assert.Equal(t, rootStatus, response.Code, response.Body.String())
					response = middlewareBearerRequest(router, "/api/user/", credential.raw)
					assert.Equal(t, adminStatus, response.Code, response.Body.String())
					for _, path := range []string{"/api/user/self", "/api/pricing"} {
						response = middlewareBearerRequest(router, path, credential.raw)
						require.Equal(t, http.StatusOK, response.Code, response.Body.String())
						var body struct {
							ID   int `json:"id"`
							Role int `json:"role"`
						}
						require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
						assert.Equal(t, user.Id, body.ID, path)
						assert.Equal(t, role, body.Role, path)
					}
				})
			}
			stored, err := model.GetUserById(user.Id, false)
			require.NoError(t, err)
			assert.Equal(t, role, stored.Role)
			if role == common.RoleCommonUser {
				const callbackName = "test:dashboard-auth-user-read-failure"
				require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
					if tx.Statement.Table == "users" {
						tx.AddError(errors.New("forced user database read failure"))
					}
				}))
				t.Cleanup(func() { model.DB.Callback().Query().Remove(callbackName) })
				response := middlewareBearerRequest(router, "/api/user/self", bundle.AccessToken)
				assert.Equal(t, http.StatusOK, response.Code, "a valid cache hit must not query the user table")
				require.NoError(t, redisClient.HSet(t.Context(), fmt.Sprintf("user:%d", user.Id), "CacheMAC", "tampered", "Role", common.RoleRootUser).Err())
				response = middlewareBearerRequest(router, "/api/perf-metrics", bundle.AccessToken)
				assert.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
				assert.Contains(t, response.Body.String(), "AUTH_INTERNAL_ERROR")
			}
		})
	}
}

func TestTryUserAuthCredentialClassification(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	gin.SetMode(gin.TestMode)

	patUser := createMiddlewarePATUser(t, "optional-pat-user", "optional.pat.with-dots")
	internalUser := createMiddlewarePATUser(t, "optional-session-user", "unrelated-pat")
	scopedPAT, _ := createMiddlewareScopedToken(t, patUser.Id, 0, "profile:read")
	now := time.Now().Unix()
	session := &model.UserSession{
		SID:             "optional-auth-session",
		UserID:          internalUser.Id,
		Version:         1,
		UserAuthVersion: internalUser.AuthVersion,
		Status:          model.UserSessionStatusActive,
		RefreshHash:     "refresh-hash",
		LoginMethod:     "password",
		LastActiveAt:    now,
		ExpiresAt:       now + 3600,
	}
	require.NoError(t, model.CreateUserSession(session))
	identity := service.AuthIdentity{
		UserID:          internalUser.Id,
		SessionID:       session.SID,
		UserAuthVersion: session.UserAuthVersion,
		SessionVersion:  session.Version,
	}
	accessToken, _, err := service.IssueAccessToken(identity)
	require.NoError(t, err)
	require.NoError(t, model.DB.AutoMigrate(&model.AuthFlow{}))
	binding, err := service.BindVerificationOperation(service.VerificationOperation{Scope: "channel.key.read", Context: []byte(`{"channel_id":123}`)})
	require.NoError(t, err)
	securityProof, _, err := service.IssueSecurityProof(identity, "2fa", binding)
	require.NoError(t, err)
	externalToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": "external-issuer",
		"aud": "external-audience",
		"exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString([]byte("external-secret"))
	require.NoError(t, err)

	router := gin.New()
	router.GET("/optional", TryUserAuth(), func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"id":               c.GetInt("id"),
			"use_access_token": c.GetBool("use_access_token"),
		})
	})

	tests := []struct {
		name          string
		token         string
		wantStatus    int
		wantUserID    int
		wantPAT       bool
		wantErrorCode string
	}{
		{name: "no authorization header", wantStatus: http.StatusOK},
		{name: "opaque unmatched credential", token: "opaque-relay-key", wantStatus: http.StatusOK},
		{name: "dotted unmatched credential", token: "ordinary.key.with-dots", wantStatus: http.StatusOK},
		{name: "third party jwt", token: externalToken, wantStatus: http.StatusOK},
		{name: "valid pat", token: "optional.pat.with-dots", wantStatus: http.StatusOK, wantUserID: patUser.Id, wantPAT: true},
		{name: "scoped pat outside its grant stays anonymous", token: scopedPAT, wantStatus: http.StatusOK},
		{name: "valid internal access jwt", token: accessToken, wantStatus: http.StatusOK, wantUserID: internalUser.Id},
		{name: "expired internal access jwt", token: issueExpiredDashboardAccessToken(t, identity), wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_TOKEN_EXPIRED"},
		{name: "tampered internal access jwt", token: tamperDashboardToken(accessToken), wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_UNAUTHORIZED"},
		{name: "security proof used as access", token: securityProof, wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_UNAUTHORIZED"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/optional", nil)
			if test.token != "" {
				request.Header.Set("Authorization", "Bearer "+test.token)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			assert.Equal(t, test.wantStatus, response.Code)
			if test.wantErrorCode != "" {
				assert.Contains(t, response.Body.String(), test.wantErrorCode)
				return
			}
			var body struct {
				ID             int  `json:"id"`
				UseAccessToken bool `json:"use_access_token"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(t, test.wantUserID, body.ID)
			assert.Equal(t, test.wantPAT, body.UseAccessToken)
		})
	}

	requiredRouter := gin.New()
	requiredRouter.GET("/required", UserAuth(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	requiredRequest := httptest.NewRequest(http.MethodGet, "/required", nil)
	requiredRequest.Header.Set("Authorization", "Bearer ordinary-unmatched-key")
	requiredResponse := httptest.NewRecorder()
	requiredRouter.ServeHTTP(requiredResponse, requiredRequest)
	assert.Equal(t, http.StatusUnauthorized, requiredResponse.Code, "required dashboard authentication must not adopt optional-auth fallback semantics")

	var patUserQueries int
	forcedCacheError := errors.New("forced PAT user cache lookup failure")
	const callbackName = "test:optional-auth-pat-user-cache-failure"
	require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Table != "users" {
			return
		}
		patUserQueries++
		if patUserQueries == 2 {
			tx.AddError(forcedCacheError)
		}
	}))
	cacheFailureRequest := httptest.NewRequest(http.MethodGet, "/optional", nil)
	cacheFailureRequest.Header.Set("Authorization", "Bearer optional.pat.with-dots")
	cacheFailureResponse := httptest.NewRecorder()
	router.ServeHTTP(cacheFailureResponse, cacheFailureRequest)
	model.DB.Callback().Query().Remove(callbackName)
	assert.Equal(t, http.StatusInternalServerError, cacheFailureResponse.Code)
	assert.Contains(t, cacheFailureResponse.Body.String(), "AUTH_INTERNAL_ERROR")

	sqlDB, err := model.DB.DB()
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())
	databaseFailureRequest := httptest.NewRequest(http.MethodGet, "/optional", nil)
	databaseFailureRequest.Header.Set("Authorization", "Bearer database-failure-key")
	databaseFailureResponse := httptest.NewRecorder()
	router.ServeHTTP(databaseFailureResponse, databaseFailureRequest)
	assert.Equal(t, http.StatusInternalServerError, databaseFailureResponse.Code)
	assert.Contains(t, databaseFailureResponse.Body.String(), "AUTH_INTERNAL_ERROR")
}

// Self-deleting an account soft-deletes the user but leaves its API keys in
// place; those keys must be rejected as invalid, not as a database failure,
// including when Redis still held the owner from an earlier request.
func TestTokenAuthRejectsKeysOfDeletedUser(t *testing.T) {
	require.NoError(t, i18n.Init())
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/v1/chat/completions", TokenAuth(), func(c *gin.Context) { c.Status(http.StatusOK) })
	router.GET("/api/usage/token", TokenAuthReadOnly(), func(c *gin.Context) { c.Status(http.StatusOK) })
	request := func(path, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer sk-"+key)
		req.Header.Set("Accept-Language", "zh-CN")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}

	for _, redisEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%t", redisEnabled), func(t *testing.T) {
			setupDashboardAuthMiddlewareTest(t)
			if redisEnabled {
				useRateLimitMiniRedis(t)
			}
			require.NoError(t, model.DB.AutoMigrate(&model.Token{}, &model.QXChatIdentity{}))
			t.Setenv("LOG_SQL_DSN", "")
			// Shares the main database and initializes its quoted column names,
			// which the API key lookup needs.
			require.NoError(t, model.InitLogDB())
			user := createMiddlewarePATUser(t, "deleted-key-owner", "deleted-key-owner-pat")
			key := "deletedownerkey0123456789abcdefghijklmnopqrstuvwx"
			require.NoError(t, model.DB.Create(&model.Token{
				UserId: user.Id, Key: key, Name: "owner key", Status: common.TokenStatusEnabled,
				ExpiredTime: -1, UnlimitedQuota: true,
			}).Error)

			for _, path := range []string{"/v1/chat/completions", "/api/usage/token"} {
				assert.Equal(t, http.StatusOK, request(path, key).Code, path)
			}
			_, err := model.DeleteUserById(user.Id)
			require.NoError(t, err)
			for _, path := range []string{"/v1/chat/completions", "/api/usage/token"} {
				response := request(path, key)
				assert.Equal(t, http.StatusUnauthorized, response.Code, path)
				unknown := request(path, "unknown-key")
				require.Equal(t, http.StatusUnauthorized, unknown.Code, path)
				assert.JSONEq(t, unknown.Body.String(), response.Body.String(), path)
			}
		})
	}
}

func createMiddlewareScopedToken(t *testing.T, userID int, expiresAt int64, scopes ...string) (string, *model.UserAccessToken) {
	t.Helper()
	suffix, err := common.GenerateRandomCharsKey(43)
	require.NoError(t, err)
	raw := model.AccessTokenPrefix + suffix
	token := &model.UserAccessToken{Name: "middleware token", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw), ExpiresAt: expiresAt}
	require.NoError(t, token.SetScopes(scopes))
	require.NoError(t, model.CreateUserAccessToken(userID, token, service.AccessTokenMaxPerUser))
	return raw, token
}

func middlewareBearerRequest(router *gin.Engine, path, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

func TestUserAuthAppliesAccessTokenRouteRules(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	gin.SetMode(gin.TestMode)
	wasMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = wasMaster })
	require.NoError(t, model.DB.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	require.NoError(t, authz.Init(model.DB))
	// The channel router declares this rule when it registers the route.
	DeclareAccessTokenPermissionRoute(http.MethodGet, "/api/channel/", authz.ChannelRead)

	legacy := "middleware-legacy-token"
	admin := createMiddlewarePATUser(t, "route-rule-admin", legacy)
	require.NoError(t, model.DB.Model(admin).Update("role", common.RoleAdminUser).Error)
	profile, _ := createMiddlewareScopedToken(t, admin.Id, 0, "profile:read")
	usage, _ := createMiddlewareScopedToken(t, admin.Id, 0, "usage:read")
	channel, _ := createMiddlewareScopedToken(t, admin.Id, time.Now().Unix()+3600, "channel:read")
	expired, _ := createMiddlewareScopedToken(t, admin.Id, time.Now().Unix()-1, "profile:read")

	ok := func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"id": c.GetInt("id")}) }
	router := gin.New()
	router.GET("/api/user/self", UserAuth(), ok)
	router.GET("/api/log/self/usage", UserAuth(), ok)
	router.GET("/api/user/access_tokens", UserAuth(), ok)
	router.GET("/api/undeclared", UserAuth(), ok)
	router.GET("/api/channel/", AdminAuth(), RequirePermission(authz.ChannelRead), ok)
	router.GET("/api/pricing", TryUserAuth(), ok)

	for _, test := range []struct {
		name, path, token, code, reason string
		status                          int
	}{
		{name: "granted scope on a never expiring token", path: "/api/user/self", token: profile, status: http.StatusOK},
		{name: "read own usage with usage scope", path: "/api/log/self/usage", token: usage, status: http.StatusOK},
		{name: "own usage requires usage scope", path: "/api/log/self/usage", token: profile, status: http.StatusForbidden, code: "ACCESS_TOKEN_SCOPE_DENIED", reason: "scope_denied"},
		{name: "missing scope", path: "/api/user/self", token: channel, status: http.StatusForbidden, code: "ACCESS_TOKEN_SCOPE_DENIED", reason: "scope_denied"},
		{name: "undeclared route", path: "/api/undeclared", token: profile, status: http.StatusForbidden, code: "ACCESS_TOKEN_ROUTE_UNDECLARED", reason: "route_undeclared"},
		{name: "session route", path: "/api/user/access_tokens", token: profile, status: http.StatusForbidden, code: "AUTH_SESSION_REQUIRED", reason: "session_required"},
		{name: "permission route with its scope", path: "/api/channel/", token: channel, status: http.StatusOK},
		{name: "permission route without its scope", path: "/api/channel/", token: profile, status: http.StatusForbidden, code: "ACCESS_TOKEN_SCOPE_DENIED", reason: "scope_denied"},
		{name: "expired token", path: "/api/user/self", token: expired, status: http.StatusUnauthorized, code: "ACCESS_TOKEN_EXPIRED", reason: "expired"},
		{name: "legacy token before the deadline", path: "/api/user/self", token: legacy, status: http.StatusOK},
		{name: "legacy token on a session route", path: "/api/user/access_tokens", token: legacy, status: http.StatusForbidden, code: "AUTH_SESSION_REQUIRED", reason: "session_required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := middlewareBearerRequest(router, test.path, test.token)
			assert.Equal(t, test.status, response.Code, response.Body.String())
			if test.code != "" {
				assert.Contains(t, response.Body.String(), `"code":"`+test.code+`"`)
			}
			var audit model.AuditLog
			require.NoError(t, model.LOG_DB.Where("category = ?", model.AuditCategoryAccessToken).Order("id desc").First(&audit).Error)
			assert.Equal(t, model.AccessTokenFingerprint(test.token), audit.TokenRef)
			assert.Equal(t, test.status, audit.Status)
			if test.reason == "" {
				return
			}
			require.NotNil(t, audit.Other.Op)
			params, err := common.Marshal(audit.Other.Op.Params)
			require.NoError(t, err)
			assert.Contains(t, string(params), `"failure_reason":"`+test.reason+`"`)
			if test.code == "ACCESS_TOKEN_SCOPE_DENIED" {
				assert.Contains(t, string(params), `"required_scope":"`)
			}
		})
	}

	// The token grant never widens the account: revoking the Casbin permission
	// rejects a token that still carries the scope.
	require.NoError(t, authz.SetUserPermissions(admin.Id, authz.PermissionsMap{authz.ResourceChannel: {authz.ActionRead: false}}))
	response := middlewareBearerRequest(router, "/api/channel/", channel)
	assert.Equal(t, http.StatusForbidden, response.Code)
	assert.NotContains(t, response.Body.String(), "ACCESS_TOKEN_SCOPE_DENIED")

	require.NoError(t, model.DB.Model(admin).Update("status", common.UserStatusDisabled).Error)
	response = middlewareBearerRequest(router, "/api/user/self", profile)
	assert.Equal(t, http.StatusUnauthorized, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"AUTH_USER_DISABLED"`)
	require.NoError(t, model.DB.Model(admin).Update("status", common.UserStatusEnabled).Error)
	assert.Equal(t, http.StatusOK, middlewareBearerRequest(router, "/api/user/self", profile).Code, "disabling a user keeps the token")

	require.NoError(t, model.DB.Model(&model.Option{}).Where(&model.Option{Key: "LegacyAccessTokenRetireAt"}).Update("value", fmt.Sprint(time.Now().Unix()-1)).Error)
	require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))
	response = middlewareBearerRequest(router, "/api/user/self", legacy)
	assert.Equal(t, http.StatusUnauthorized, response.Code)
	assert.Contains(t, response.Body.String(), `"code":"ACCESS_TOKEN_LEGACY_RETIRED"`)
	response = middlewareBearerRequest(router, "/api/pricing", legacy)
	assert.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"id":0}`, response.Body.String(), "optional authentication treats a retired token as anonymous")
	assert.Equal(t, http.StatusOK, middlewareBearerRequest(router, "/api/user/self", profile).Code, "the deadline only retires legacy tokens")
}

func TestAccessTokenIdentityAndSingleLookup(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	gin.SetMode(gin.TestMode)
	legacy := "middleware-identity-legacy"
	user := createMiddlewarePATUser(t, "identity-user", legacy)
	scoped, token := createMiddlewareScopedToken(t, user.Id, 0, "profile:read")

	router := gin.New()
	router.Use(AccessTokenAudit())
	router.GET("/api/user/self", UserAuth(), func(c *gin.Context) {
		_, session := GetSessionAuthIdentity(c)
		identity, stepUp := GetStepUpIdentity(c)
		c.JSON(http.StatusOK, gin.H{"session": session, "step_up": stepUp, "identity": identity})
	})

	var queries []string
	const callbackName = "test:access-token-lookup-count"
	require.NoError(t, model.DB.Callback().Query().After("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		queries = append(queries, tx.Statement.Table+" "+tx.Statement.SQL.String())
	}))
	t.Cleanup(func() { model.DB.Callback().Query().Remove(callbackName) })
	countQueries := func(table, fragment string) int {
		count := 0
		for _, query := range queries {
			if strings.HasPrefix(query, table+" ") && strings.Contains(query, fragment) {
				count++
			}
		}
		return count
	}

	for _, test := range []struct {
		name, token string
		stepUp      bool
		tokenTable  int
		legacyQuery int
	}{
		{name: "scoped token", token: scoped, stepUp: true, tokenTable: 1},
		{name: "legacy token", token: legacy, legacyQuery: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			queries = nil
			response := middlewareBearerRequest(router, "/api/user/self", test.token)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var body struct {
				Session  bool                 `json:"session"`
				StepUp   bool                 `json:"step_up"`
				Identity service.AuthIdentity `json:"identity"`
			}
			require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
			assert.False(t, body.Session, "an access token is never a browser session")
			assert.Equal(t, test.stepUp, body.StepUp)
			if test.stepUp {
				assert.Equal(t, service.AuthIdentity{UserID: user.Id, SessionID: model.AccessTokenSessionID(token.Id), UserAuthVersion: user.AuthVersion, SessionVersion: model.AccessTokenSessionVersion}, body.Identity)
			}
			// The access audit and authentication share one lookup: the
			// credential query plus the owner's user row.
			assert.Len(t, queries, 2)
			assert.Equal(t, test.tokenTable, countQueries("user_access_tokens", "token_hash"))
			assert.Equal(t, test.legacyQuery, countQueries("users", "access_token = "))
		})
	}
}

func TestAPIKeyFromWebSocketSubprotocol(t *testing.T) {
	tests := []struct {
		name      string
		protocols string
		wantKey   string
		wantOK    bool
	}{
		{
			name:      "responses protocol only",
			protocols: "responses",
			wantOK:    false,
		},
		{
			name:      "realtime protocol only",
			protocols: "realtime",
			wantOK:    false,
		},
		{
			name:      "responses with insecure key",
			protocols: "responses, openai-insecure-api-key.sk-test",
			wantKey:   "sk-test",
			wantOK:    true,
		},
		{
			name:      "realtime with beta and insecure key",
			protocols: "realtime, openai-insecure-api-key.sk-realtime, openai-beta.realtime-v1",
			wantKey:   "sk-realtime",
			wantOK:    true,
		},
		{
			name:      "empty insecure key",
			protocols: "responses, openai-insecure-api-key.",
			wantOK:    false,
		},
		{
			name:      "bare insecure marker is not a key",
			protocols: "openai-insecure-api-key",
			wantOK:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotKey, gotOK := apiKeyFromWebSocketSubprotocol(tt.protocols)
			assert.Equal(t, tt.wantOK, gotOK)
			assert.Equal(t, tt.wantKey, gotKey)
		})
	}
}

func TestApplyWebSocketSubprotocolAuthorizationDoesNotOverrideProtocolOnly(t *testing.T) {
	header := http.Header{}
	header.Set("Authorization", "Bearer sk-original")
	header.Set("Sec-WebSocket-Protocol", "responses")
	header.Add("Sec-WebSocket-Protocol", "openai-beta.realtime-v1")

	assert.False(t, applyWebSocketSubprotocolAuthorization(header))
	assert.Equal(t, "Bearer sk-original", header.Get("Authorization"))
}

func TestApplyWebSocketSubprotocolAuthorizationOverridesWithInsecureKey(t *testing.T) {
	header := http.Header{}
	header.Set("Authorization", "Bearer sk-original")
	header.Set("Sec-WebSocket-Protocol", "responses, openai-insecure-api-key.sk-from-protocol")

	assert.True(t, applyWebSocketSubprotocolAuthorization(header))
	assert.Equal(t, "Bearer sk-from-protocol", header.Get("Authorization"))
}

func TestApplyWebSocketSubprotocolAuthorizationReadsRepeatedHeaders(t *testing.T) {
	header := http.Header{}
	header.Set("Authorization", "Bearer sk-original")
	header.Add("Sec-WebSocket-Protocol", "responses")
	header.Add("Sec-WebSocket-Protocol", "openai-insecure-api-key.sk-later-field")

	assert.True(t, applyWebSocketSubprotocolAuthorization(header))
	assert.Equal(t, "Bearer sk-later-field", header.Get("Authorization"))
}

func TestCommunityAccountRelay(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { testCommunityAccountRelay(t, sqlite.Open(":memory:")) })
	if dsn := os.Getenv("TEST_MYSQL_DSN"); dsn != "" {
		t.Run("mysql", func(t *testing.T) { testCommunityAccountRelay(t, mysql.Open(dsn)) })
	}
	if dsn := os.Getenv("TEST_POSTGRES_DSN"); dsn != "" {
		t.Run("postgres", func(t *testing.T) { testCommunityAccountRelay(t, postgres.Open(dsn)) })
	}
}

func testCommunityAccountRelay(t *testing.T, driver gorm.Dialector) {
	setupDashboardAuthDatabase(t, driver)
	const issue = "/api/user/community-relay"
	const body = `{"group":"default","model":"example","path":"/async-images/v1/tasks"}`
	const submit = "/v1/images/generations"
	const requestBody = `{"model":"example"}`
	const client = "https://community.example"
	key := strings.Repeat("a", 64)
	t.Setenv("COMMUNITY_WALLET_CLIENT_ID", client)
	t.Setenv("COMMUNITY_WALLET_SECRET", strings.Repeat("w", 32))
	t.Setenv("COMMUNITY_ACCOUNT_RELAY_ENABLED", "true")
	t.Setenv("UNIFIED_WALLET_ENABLED", "true")
	t.Setenv("UNIFIED_WALLET_QUOTA_PER_CNY", "5000")
	prev := common.CryptoSecret
	common.CryptoSecret = strings.Repeat("k", 32)
	t.Cleanup(func() { common.CryptoSecret = prev })
	t.Setenv("CRYPTO_SECRET", common.CryptoSecret)
	require.NoError(t, model.DB.AutoMigrate(&model.Ability{}, &model.Task{}))
	require.NoError(t, model.MigrateUnifiedWallet(model.DB))
	if driver.Name() != "sqlite" {
		model.DB = model.DB.Begin()
		require.NoError(t, model.DB.Error)
		t.Cleanup(func() { assert.NoError(t, model.DB.Rollback().Error) })
	}
	user := createMiddlewarePATUser(t, "community-relay", "unrelated-pat")
	require.NoError(t, model.DB.Model(user).Update("quota", 50).Error)
	session, err := service.CreateLoginSession(user.Id, "password", "127.0.0.1", "test")
	require.NoError(t, err)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "example", ChannelId: 1, Enabled: true}).Error)
	lot := model.UnifiedWalletLot{UserID: user.Id, Kind: model.WalletCharity, Reference: "test", InitialQuota: 100, RemainingQuota: 100, InitialPoints: 100}
	require.NoError(t, model.DB.Create(&lot).Error)
	walletID := model.WalletReference("community", client, fmt.Sprint(user.Id), key)
	router := gin.New()
	api := router.Group("/api", RegistrationSource())
	api.POST("/user/community-relay", DisableCache(), UserAuth(), AnonymousRequestBodyLimit(), CommunityWalletProof(), CommunityWalletOwner(), IssueCommunityRelay)
	api.POST("/user/other", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.Use(CommunityWalletProof(), TokenAuth(), CommunityWalletOwner())
	handler := func(c *gin.Context) {
		assert.Equal(t, user.Id, c.GetInt("id"))
		assert.Zero(t, c.GetInt("token_id"))
		assert.Equal(t, "default", c.GetString("token_group"))
		if c.Request.Method == http.MethodPost {
			info := &relaycommon.RelayInfo{UserId: c.GetInt("id"), TokenId: c.GetInt("token_id"), TokenUnlimited: c.GetBool("token_unlimited_quota")}
			info.UserSetting.BillingPreference = "subscription_only"
			billing, apiErr := service.NewBillingSession(c, info, 125)
			require.Nil(t, apiErr)
			require.Equal(t, walletID, info.WalletOperationID)
			require.NoError(t, model.DB.First(&lot, lot.ID).Error)
			assert.Zero(t, lot.RemainingQuota)
			var operations []model.UnifiedWalletOperation
			require.NoError(t, model.DB.Where("user_id = ?", user.Id).Find(&operations).Error)
			require.Len(t, operations, 1)
			assert.Equal(t, model.WalletCommunity, operations[0].Mode)
			assert.Zero(t, operations[0].TokenID)
			require.Len(t, operations[0].Allocations, 2)
			assert.Equal(t, model.WalletCharity, operations[0].Allocations[0].Kind)
			assert.Equal(t, int64(100), operations[0].Allocations[0].Quota)
			assert.Equal(t, model.WalletLegacy, operations[0].Allocations[1].Kind)
			assert.Equal(t, int64(25), operations[0].Allocations[1].Quota)
			billing.Refund(c)
			billing.Refund(c)
			require.NoError(t, model.DB.First(&lot, lot.ID).Error)
			assert.Equal(t, int64(100), lot.RemainingQuota)
			require.NoError(t, model.DB.First(user, user.Id).Error)
			assert.Equal(t, 50, user.Quota)
		}
		c.Status(http.StatusNoContent)
	}
	router.POST(submit, handler)
	router.POST("/v1/chat/completions", handler)
	for _, route := range []string{"/v1/messages", "/v1/responses", "/v1/images/edits", "/v1/videos", "/v1beta/models/*model"} {
		router.POST(route, func(c *gin.Context) {
			assert.Equal(t, user.Id, c.GetInt("id"))
			assert.Equal(t, "default", c.GetString("group"))
			c.Status(http.StatusNoContent)
		})
	}
	router.GET("/v1/*rest", handler)
	nonce := 0
	send := func(path, body, bearer, operation string, owner int, mediaType ...string) *httptest.ResponseRecorder {
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		if len(mediaType) > 0 {
			req.Header.Set("Content-Type", mediaType[0])
		}
		if operation != "" {
			nonce++
			stamp, n := fmt.Sprint(time.Now().Unix()), fmt.Sprintf("%032x", nonce)
			canonical := strings.Join([]string{"community-wallet-v1", client, fmt.Sprint(owner), stamp, n, method, path, operation, fmt.Sprintf("%x", sha256.Sum256([]byte(body)))}, "\n")
			req.Header.Set("X-Community-User", fmt.Sprint(owner))
			req.Header.Set("X-Community-Client", client)
			req.Header.Set("X-Community-Timestamp", stamp)
			req.Header.Set("X-Community-Nonce", n)
			req.Header.Set("X-Community-Signature", common.GenerateHMACWithKey([]byte(strings.Repeat("w", 32)), canonical))
			req.Header.Set("Idempotency-Key", operation)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}
	for _, bad := range []string{strings.Replace(body, "default", "invalid", 1), strings.Replace(body, "example", "invalid", 1), strings.Replace(body, "/async-images/v1/tasks", "/v1/models", 1)} {
		assert.Equal(t, 403, send(issue, bad, session.AccessToken, key, user.Id).Code)
	}
	assert.Equal(t, 403, send(issue, body, session.AccessToken, "", user.Id).Code)
	assert.Equal(t, 403, send(issue, body, session.AccessToken, key, user.Id+1).Code)
	assert.GreaterOrEqual(t, send(issue, body, "unrelated-pat", key, user.Id).Code, 400)
	assert.Equal(t, http.StatusForbidden, send("/api/user/other", body, session.AccessToken, key, user.Id).Code)
	mixed := httptest.NewRequest(http.MethodPost, issue, strings.NewReader(body))
	mixed.Header.Set("X-Community-Client-IP", "192.0.2.1")
	rejected := httptest.NewRecorder()
	router.ServeHTTP(rejected, mixed)
	assert.Equal(t, http.StatusForbidden, rejected.Code)
	assert.Contains(t, rejected.Body.String(), "REGISTRATION_SOURCE_AUTH_FAILED")
	response := send(issue, body, session.AccessToken, key, user.Id)
	require.Equal(t, 200, response.Code)
	var issued struct {
		Success bool
		Data    struct {
			Ticket string
			UserID int
		}
	}
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &issued))
	require.True(t, issued.Success)
	require.Equal(t, user.Id, issued.Data.UserID)
	ticket := issued.Data.Ticket
	require.LessOrEqual(t, len(ticket), 512)
	require.True(t, strings.HasPrefix(ticket, "ca1."))
	const aliasBody = `{"group":"default","model":"qwen3-max@thinking:on","path":"/v1/messages"}`
	aliasOperation := strings.Repeat("c", 64)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "default", Model: "qwen3-max", ChannelId: 2, Enabled: true}).Error)
	alias := send(issue, aliasBody, session.AccessToken, aliasOperation, user.Id)
	if assert.Equal(t, http.StatusOK, alias.Code) {
		require.NoError(t, common.Unmarshal(alias.Body.Bytes(), &issued))
		assert.Equal(t, 401, send("/v1/messages", `{"model":"qwen3-max"}`, issued.Data.Ticket, aliasOperation, user.Id).Code)
		assert.Equal(t, 204, send("/v1/messages", `{"model":"qwen3-max@thinking:on"}`, issued.Data.Ticket, aliasOperation, user.Id).Code)
	}
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = 2").Update("enabled", false).Error)
	assert.Equal(t, 403, send(issue, aliasBody, session.AccessToken, aliasOperation, user.Id).Code)
	aged := func(original string, age int64) string {
		raw, err := base64.RawURLEncoding.DecodeString(strings.Split(original, ".")[1])
		require.NoError(t, err)
		var token communityTicket
		require.NoError(t, common.Unmarshal(raw, &token))
		token.Issued = time.Now().Unix() - age
		raw, err = common.Marshal(token)
		require.NoError(t, err)
		payload := base64.RawURLEncoding.EncodeToString(raw)
		return "ca1." + payload + "." + communityTicketMAC(payload)
	}
	const geminiPath = "/v1beta/models/example:generateContent"
	const geminiBody = `{"group":"default","model":"example","path":"/v1beta/models/example:generateContent","nativeImage":true}`
	imageOperation := strings.Repeat("d", 64)
	image := send(issue, geminiBody, session.AccessToken, imageOperation, user.Id)
	require.Equal(t, http.StatusOK, image.Code)
	require.NoError(t, common.Unmarshal(image.Body.Bytes(), &issued))
	const imagePayload = `{"contents":[],"generationConfig":{"responseModalities":["IMAGE"]}}`
	assert.Equal(t, 401, send(geminiPath, imagePayload, aged(issued.Data.Ticket, 80*60), imageOperation, user.Id).Code)
	assert.Equal(t, 204, send(geminiPath, imagePayload, aged(issued.Data.Ticket, 75*60), imageOperation, user.Id).Code)
	for idx, path := range []string{"/v1/messages", "/v1/responses", "/async-images/v1/edits", "/async-videos/v1/tasks", "/v1beta/models/example:generateContent", "/v1beta/models/example:streamGenerateContent?alt=sse"} {
		operation := fmt.Sprintf("%064x", idx+1)
		reply := send(issue, strings.Replace(body, "/async-images/v1/tasks", path, 1), session.AccessToken, operation, user.Id)
		require.Equal(t, http.StatusOK, reply.Code, path)
		require.NoError(t, common.Unmarshal(reply.Body.Bytes(), &issued))
		payload, contentType := requestBody, gin.MIMEJSON
		switch path {
		case "/async-images/v1/edits", "/async-videos/v1/tasks":
			var form strings.Builder
			writer := multipart.NewWriter(&form)
			require.NoError(t, writer.WriteField("model", "example"))
			require.NoError(t, writer.Close())
			payload, contentType = form.String(), writer.FormDataContentType()
			if path == "/async-images/v1/edits" {
				path = "/v1/images/edits"
			} else {
				path = "/v1/videos"
				assert.Equal(t, 401, send(path, payload, aged(issued.Data.Ticket, 135*60), operation, user.Id, contentType).Code)
				issued.Data.Ticket = aged(issued.Data.Ticket, 130*60)
			}
		default:
			if strings.HasPrefix(path, "/v1beta/") {
				payload = `{"contents":[]}`
				assert.Equal(t, 401, send(path, payload, aged(issued.Data.Ticket, 35*60), operation, user.Id).Code)
			}
		}
		assert.Equal(t, http.StatusNoContent, send(path, payload, issued.Data.Ticket, operation, user.Id, contentType).Code, path)
	}
	t.Setenv("COMMUNITY_ACCOUNT_RELAY_ENABLED", "false")
	assert.Equal(t, 503, send(issue, body, session.AccessToken, key, user.Id).Code)
	assert.Equal(t, 401, send("/v1/models", "", tamperDashboardToken(ticket), "", user.Id).Code)
	assert.Equal(t, 401, send(submit, requestBody, ticket, "", user.Id).Code)
	assert.Equal(t, 401, send(submit, requestBody, ticket, key, user.Id+1).Code)
	assert.Equal(t, 401, send(submit, requestBody, ticket, strings.Repeat("b", 64), user.Id).Code)
	assert.Equal(t, 401, send(submit, `{"model":"other"}`, ticket, key, user.Id).Code)
	assert.Equal(t, 401, send("/v1/chat/completions", requestBody, ticket, key, user.Id).Code)
	readOnly := aged(ticket, 80*60)
	assert.Equal(t, 401, send(submit, requestBody, readOnly, key, user.Id).Code)
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = 1").Update("enabled", false).Error)
	assert.Equal(t, 401, send(submit, requestBody, ticket, key, user.Id).Code)
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = 1").Update("enabled", true).Error)
	assert.Equal(t, 204, send(submit, requestBody, aged(ticket, 75*60), key, user.Id).Code)
	for id, op := range map[string]string{"mine": walletID, "other": "another-operation"} {
		require.NoError(t, model.DB.Create(&model.Task{TaskID: id, UserId: user.Id, PrivateData: model.TaskPrivateData{WalletOperationID: op}}).Error)
	}
	preflight := send("/v1/models", "", readOnly, "", user.Id)
	assert.Equal(t, 200, preflight.Code)
	assert.Equal(t, key, preflight.Header().Get("X-Community-Idempotency-Key"))
	assert.Equal(t, fmt.Sprint(user.Id), preflight.Header().Get("X-Community-User"))
	for _, path := range []string{"/v1/tasks/mine", "/v1/tasks/mine/artifacts", "/v1/tasks/mine/artifacts/image.png/content", "/v1/videos/mine/content"} {
		assert.Equal(t, 204, send(path, "", readOnly, "", user.Id).Code, path)
	}
	assert.Equal(t, 401, send("/v1/tasks/other", "", ticket, "", user.Id).Code)
	assert.Equal(t, 401, send("/v1/tasks/mine", "", aged(ticket, communityReadSeconds), "", user.Id).Code)
	// Keep the expected duplicate-key violation last in the PostgreSQL test transaction.
	assert.Equal(t, 401, send(submit, requestBody, ticket, key, user.Id).Code)
}

func TestUnifiedWalletProofRejectsTamperingReplayAndWrongOwner(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	t.Setenv("UNIFIED_WALLET_ENABLED", "true")
	t.Setenv("UNIFIED_WALLET_QUOTA_PER_CNY", "5000")
	secret := strings.Repeat("wallet-proof-secret-", 3)
	t.Setenv("COMMUNITY_WALLET_SECRET", secret)
	t.Setenv("COMMUNITY_WALLET_CLIENT_ID", "https://community.example")
	require.NoError(t, model.MigrateUnifiedWallet(model.DB))
	router := gin.New()
	router.Use(CommunityWalletProof(), func(c *gin.Context) { c.Set("id", 10); c.Next() }, CommunityWalletOwner())
	handler := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	router.POST("/v1/chat/completions", handler)
	router.POST("/v1/images/generations", handler)
	for index, scenario := range []string{"valid", "body", "query", "user-header", "wrong-owner", "expired", "future", "signature", "partial", "compressed", "replay"} {
		t.Run(scenario, func(t *testing.T) {
			path, body, user := "/v1/chat/completions?model=one", `{"model":"one","messages":[]}`, "10"
			timestamp := time.Now().Unix()
			if scenario == "expired" {
				timestamp -= 61
			}
			if scenario == "future" {
				timestamp += 61
			}
			if scenario == "wrong-owner" {
				user = "11"
			}
			nonce := fmt.Sprintf("%032x", index+1)
			stamp := fmt.Sprint(timestamp)
			requestID := "community-request-00001"
			bodyHash := sha256.Sum256([]byte(body))
			canonical := strings.Join([]string{"community-wallet-v1", "https://community.example", user, stamp, nonce, http.MethodPost, path, requestID, fmt.Sprintf("%x", bodyHash)}, "\n")
			mac := hmac.New(sha256.New, []byte(secret))
			_, err := mac.Write([]byte(canonical))
			require.NoError(t, err)
			signature := fmt.Sprintf("%x", mac.Sum(nil))
			if scenario == "body" {
				body = `{"model":"two","messages":[]}`
			}
			if scenario == "query" {
				path = "/v1/chat/completions?model=two"
			}
			if scenario == "user-header" {
				user = "11"
			}
			if scenario == "signature" {
				signature = strings.Repeat("0", 64)
			}
			makeRequest := func() *http.Request {
				request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Community-Client", "https://community.example")
				request.Header.Set("X-Community-User", user)
				request.Header.Set("X-Community-Timestamp", stamp)
				request.Header.Set("X-Community-Nonce", nonce)
				request.Header.Set("X-Community-Signature", signature)
				request.Header.Set("Idempotency-Key", requestID)
				if scenario == "partial" {
					request.Header.Del("X-Community-Signature")
				}
				if scenario == "compressed" {
					request.Header.Set("Content-Encoding", "gzip")
				}
				return request
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, makeRequest())
			expected := http.StatusUnauthorized
			if scenario == "valid" || scenario == "replay" {
				expected = http.StatusNoContent
			}
			assert.Equal(t, expected, response.Code, response.Body.String())
			if scenario == "replay" {
				response = httptest.NewRecorder()
				router.ServeHTTP(response, makeRequest())
				assert.Equal(t, http.StatusUnauthorized, response.Code)
			}
		})
	}
	ordinary := httptest.NewRecorder()
	router.ServeHTTP(ordinary, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`)))
	assert.Equal(t, http.StatusNoContent, ordinary.Code)
}
