package controller

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/oauth"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func setupRegistrationAbuseTest(t *testing.T) *gorm.DB {
	t.Helper()
	dialect := common.DatabaseType(os.Getenv("TEST_TASK_DB_DIALECT"))
	var driver gorm.Dialector
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		driver = sqlite.Open(filepath.ToSlash(filepath.Join(t.TempDir(), "abuse.db")) + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
	case common.DatabaseTypeMySQL:
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported database %q", dialect)
	}
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("abuse_%d_", time.Now().UnixNano())}})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(4)
	oldDB, oldLog := model.DB, model.LOG_DB
	oldMain, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldGift, oldRedis, oldMemory, oldRegister := common.QuotaForNewUser, common.RedisEnabled, common.MemoryCacheEnabled, common.RegisterEnabled
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.QuotaForNewUser, common.RedisEnabled, common.MemoryCacheEnabled, common.RegisterEnabled = 200, false, false, true
	t.Setenv("COMMUNITY_SSO_ORIGIN", communityTestOrigin)
	t.Setenv("COMMUNITY_LOTTERY_SECRET", communityLotteryCharitySecret)
	t.Setenv("UNIFIED_WALLET_ENABLED", "true")
	t.Setenv("UNIFIED_WALLET_QUOTA_PER_CNY", "500000")
	t.Setenv("QXCHAT_SHARED_WALLET_ENABLED", "0")
	base := []any{&model.User{}, &model.TopUp{}, &model.UnifiedWalletAccount{}, &model.UnifiedWalletLot{}, &model.UnifiedWalletEntry{}, &model.UnifiedWalletOperation{}, &model.UnifiedWalletPaymentReceipt{}, &model.Log{}, &model.AuthFlow{}, &model.LoginIdentifierReservation{}, &model.Token{}, &model.QXChatIdentity{}, &model.ExternalIdentityClaim{}}
	protection := []any{&model.RegistrationAccountSource{}, &model.RegistrationSourcePolicy{}, &model.RegistrationSourceObservation{}, &model.RegistrationSourceAudit{}, &model.WelfareDeviceClaim{}}
	all := append(append([]any{}, base...), protection...)
	t.Cleanup(func() {
		assert.NoError(t, db.Migrator().DropTable(all...))
		assert.NoError(t, pool.Close())
		model.DB, model.LOG_DB = oldDB, oldLog
		common.SetDatabaseTypes(oldMain, oldLogType)
		common.QuotaForNewUser, common.RedisEnabled, common.MemoryCacheEnabled, common.RegisterEnabled = oldGift, oldRedis, oldMemory, oldRegister
	})
	require.NoError(t, db.AutoMigrate(base...))
	historical := model.User{Username: "historical", AffCode: "historical", Status: common.UserStatusEnabled, Quota: 12345}
	require.NoError(t, db.Create(&historical).Error)
	require.NoError(t, db.AutoMigrate(protection...))
	// A second startup must preserve both the old wallet and the unique claim schema.
	require.NoError(t, db.AutoMigrate(all...))
	pool.SetMaxIdleConns(0)
	require.NoError(t, db.First(&historical, historical.Id).Error)
	assert.Equal(t, 12345, historical.Quota)
	pool.SetMaxIdleConns(4)
	var version string
	query := "SELECT version()"
	if dialect == common.DatabaseTypeSQLite {
		query = "SELECT sqlite_version()"
	}
	require.NoError(t, db.Raw(query).Scan(&version).Error)
	t.Logf("database: %s %s", dialect, version)
	return db
}

func abuseNewUser(source *model.RegistrationSource) (*model.User, error) {
	user := &model.User{Username: "abuse-" + uuid.NewString()[:12], Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Group: "default", RegistrationSource: source}
	err := model.DB.Transaction(func(tx *gorm.DB) error { return user.InsertWithTx(tx, 0) })
	return user, err
}

func abuseGrant(userID int, scope, period string) (*model.TopUp, bool, error) {
	return model.CreditCommunityLottery(userID, "community_lottery_"+strings.ReplaceAll(uuid.NewString(), "-", "")+"_0", 0,
		model.CommunityLotteryReward{Kind: model.WalletCharity, ValidityHours: 24, Points: 100, WelfareScope: scope, WelfarePeriod: period})
}

func TestRegistrationAbuseDatabaseMatrix(t *testing.T) {
	db := setupRegistrationAbuseTest(t)
	t.Run("same browser cap and shared IP are independent", func(t *testing.T) {
		source := &model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: "192.0.2.30"}
		users := []*model.User{}
		for range 5 {
			user, err := abuseNewUser(source)
			require.NoError(t, err)
			users = append(users, user)
		}
		assert.Equal(t, 200, users[0].Quota)
		assert.Zero(t, users[1].Quota)
		assert.True(t, users[1].RegistrationBonusHeld)
		_, err := abuseNewUser(source)
		var denied *model.RegistrationAbuseError
		require.ErrorAs(t, err, &denied)
		assert.Equal(t, "DEVICE_REGISTRATION_LIMIT", denied.Code)
		// Sharing a school or office IP does not consume another browser's slots.
		for range 6 {
			_, err = abuseNewUser(&model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: source.IPAddress})
			require.NoError(t, err)
		}
		page, err := model.ListRegistrationSources("ip", source.IPAddress, 1)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		assert.EqualValues(t, 11, page.Items[0].RegistrationCount)
		assert.Contains(t, page.Items[0].RiskFlags, "registration_burst")
		allowed, err := model.UpdateRegistrationPolicy(users[0].Id, "device", source.DeviceID, "allow_registration", "Shared household confirmed", 0)
		require.NoError(t, err)
		assert.EqualValues(t, 1, allowed.Version)
		_, err = abuseNewUser(source)
		require.NoError(t, err)
		_, err = model.UpdateRegistrationPolicy(users[0].Id, "device", source.DeviceID, "block_registration", "stale update", 0)
		assert.ErrorIs(t, err, model.ErrAbusePolicyConflict)
		_, err = model.UpdateRegistrationPolicy(users[0].Id, "ip", source.IPAddress, "block_registration", "Confirmed automated registrations", 0)
		require.NoError(t, err)
		_, err = abuseNewUser(&model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: source.IPAddress})
		require.ErrorAs(t, err, &denied)
		assert.Equal(t, "REGISTRATION_SOURCE_RESTRICTED", denied.Code)
		require.NoError(t, model.RecordRegistrationLogin(users[0].Id, *source), "existing login is still observed without being blocked")
		var audits int64
		require.NoError(t, db.Model(&model.RegistrationSourceAudit{}).Count(&audits).Error)
		assert.EqualValues(t, 2, audits)
		data, err := common.Marshal(page)
		require.NoError(t, err)
		assert.NotContains(t, string(data), common.RegistrationDeviceToken(source.DeviceID))
	})
	t.Run("scope period replay historical and paid compatibility", func(t *testing.T) {
		source := &model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: "192.0.2.40"}
		first, err := abuseNewUser(source)
		require.NoError(t, err)
		second, err := abuseNewUser(source)
		require.NoError(t, err)
		receipt, _, err := abuseGrant(first.Id, "checkin", "2026-12-08")
		require.NoError(t, err)
		_, _, err = abuseGrant(first.Id, "checkin", "2026-12-08")
		require.NoError(t, err, "same eligible account may receive separate legitimate awards")
		_, _, err = abuseGrant(second.Id, "checkin", "2026-12-08")
		var denied *model.RegistrationAbuseError
		require.ErrorAs(t, err, &denied)
		var lots int64
		require.NoError(t, db.Model(&model.UnifiedWalletLot{}).Where("user_id = ?", second.Id).Count(&lots).Error)
		assert.Zero(t, lots)
		_, _, err = abuseGrant(second.Id, "checkin", "2026-12-09")
		require.NoError(t, err)
		_, _, err = abuseGrant(second.Id, "lottery", "2026-12-08")
		require.NoError(t, err)
		_, err = model.UpdateRegistrationPolicy(first.Id, "user", strconv.Itoa(first.Id), "block_welfare", "Manual review", 0)
		require.NoError(t, err)
		_, replayed, err := model.CreditCommunityLottery(first.Id, receipt.TradeNo, 0, model.CommunityLotteryReward{Kind: model.WalletCharity, ValidityHours: 24, Points: 100, WelfareScope: "checkin", WelfarePeriod: "2026-12-08"})
		require.NoError(t, err)
		assert.True(t, replayed, "committed receipts win over later restrictions")
		_, _, err = abuseGrant(first.Id, "maintenance", "activity1")
		require.ErrorAs(t, err, &denied)
		// Existing pending grants do not have scope metadata and keep their original contract.
		_, _, err = abuseGrant(first.Id, "", "")
		require.NoError(t, err)
		var historical model.User
		require.NoError(t, db.First(&historical, "username = ?", "historical").Error)
		require.NoError(t, model.RecordRegistrationLogin(historical.Id, *source))
		_, _, err = abuseGrant(historical.Id, "checkin", "2026-12-08")
		require.NoError(t, err)
		require.NoError(t, db.First(&historical, historical.Id).Error)
		assert.Equal(t, 12345, historical.Quota)
		paid := model.TopUp{UserId: second.Id, TradeNo: "real-payment", Status: common.TopUpStatusSuccess, PaymentVerified: true, PaymentPositive: true, PaymentProvider: model.PaymentProviderEpay, PaymentCurrency: "CNY", PaymentPrincipalFen: 100, PaymentReference: "verified-real-payment"}
		require.NoError(t, db.Create(&paid).Error)
		_, _, err = abuseGrant(second.Id, "checkin", "2026-12-08")
		require.ErrorAs(t, err, &denied, "a payment assertion without its verified receipt is insufficient")
		require.NoError(t, db.Create(&model.UnifiedWalletPaymentReceipt{ID: "verified-receipt", TopUpID: paid.Id}).Error)
		require.NoError(t, db.Model(&paid).Update("payment_currency", "USD").Error)
		_, _, err = abuseGrant(second.Id, "checkin", "2026-12-08")
		require.ErrorAs(t, err, &denied, "unverifiable non-CNY net payment needs review")
		require.NoError(t, db.Model(&paid).Updates(map[string]any{"payment_currency": "CNY", "payment_refunded_fen": 100}).Error)
		_, _, err = abuseGrant(second.Id, "checkin", "2026-12-08")
		require.ErrorAs(t, err, &denied, "full refund removes automatic exemption")
		require.NoError(t, db.Model(&paid).Update("payment_refunded_fen", 50).Error)
		_, _, err = abuseGrant(second.Id, "checkin", "2026-12-08")
		require.NoError(t, err, "verified positive CNY net payment after partial refund exempts automatic household dedup")
		_, err = model.UpdateRegistrationPolicy(first.Id, "user", strconv.Itoa(second.Id), "block_welfare", "Explicit review", 0)
		require.NoError(t, err)
		_, _, err = abuseGrant(second.Id, "maintenance", "activity2")
		require.ErrorAs(t, err, &denied)
		common.QuotaForNewUser = 999
		t.Cleanup(func() { common.QuotaForNewUser = 200 })
		_, err = model.UpdateRegistrationPolicy(first.Id, "user", strconv.Itoa(second.Id), "allow_welfare", "Family account verified", 1)
		require.NoError(t, err)
		_, _, err = abuseGrant(second.Id, "maintenance", "activity2")
		require.NoError(t, err)
		var restored model.User
		require.NoError(t, db.First(&restored, second.Id).Error)
		assert.Equal(t, 200, restored.Quota)
		var held model.RegistrationAccountSource
		require.NoError(t, db.First(&held, "user_id = ?", second.Id).Error)
		assert.Zero(t, held.HeldSignupQuota)
		assert.Positive(t, held.SignupBonusReleasedAt)
		_, err = model.UpdateRegistrationPolicy(first.Id, "user", strconv.Itoa(second.Id), "allow_welfare", "Repeat release is safe", 2)
		require.NoError(t, err)
		require.NoError(t, db.First(&restored, second.Id).Error)
		assert.Equal(t, 200, restored.Quota)
	})
	t.Run("concurrent final registration slot and same benefit", func(t *testing.T) {
		source := &model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: "192.0.2.50"}
		users := []*model.User{}
		for range 4 {
			user, err := abuseNewUser(source)
			require.NoError(t, err)
			users = append(users, user)
		}
		start := make(chan struct{})
		results := make(chan error, 2)
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; _, err := abuseNewUser(source); results <- err }()
		}
		close(start)
		wg.Wait()
		close(results)
		success, held := 0, 0
		for err := range results {
			if err == nil {
				success++
			} else {
				var denied *model.RegistrationAbuseError
				require.ErrorAs(t, err, &denied)
				assert.Equal(t, "DEVICE_REGISTRATION_LIMIT", denied.Code)
				held++
			}
		}
		assert.Equal(t, 1, success)
		assert.Equal(t, 1, held)
		start = make(chan struct{})
		results = make(chan error, 2)
		for _, user := range users[:2] {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				<-start
				_, _, err := abuseGrant(id, "maintenance", "concurrent-activity")
				results <- err
			}(user.Id)
		}
		close(start)
		wg.Wait()
		close(results)
		success, held = 0, 0
		for err := range results {
			if err == nil {
				success++
			} else {
				var denied *model.RegistrationAbuseError
				require.ErrorAs(t, err, &denied)
				assert.Equal(t, "WELFARE_REVIEW_REQUIRED", denied.Code)
				held++
			}
		}
		assert.Equal(t, 1, success)
		assert.Equal(t, 1, held)
		var claims int64
		require.NoError(t, db.Model(&model.WelfareDeviceClaim{}).Where("scope = ? AND period = ? AND device_id = ?", "maintenance", "concurrent-activity", source.DeviceID).Count(&claims).Error)
		assert.EqualValues(t, 1, claims)
	})
	t.Run("OAuth creation is controlled and existing identity login remains usable", func(t *testing.T) {
		source := &model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: "192.0.2.60"}
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Set("registration_source", source)
		provider := &oauth.GitHubProvider{}
		identity := &oauth.OAuthUser{ProviderUserID: "abuse-oauth-identity", Username: "abuse-oauth"}
		user, _, err := findOrCreateOAuthUser(ctx, provider, identity, &oauth.OAuthToken{}, "")
		require.NoError(t, err)
		_, err = model.UpdateRegistrationPolicy(user.Id, "device", source.DeviceID, "block_registration", "Confirmed automation", 0)
		require.NoError(t, err)
		existing, _, err := findOrCreateOAuthUser(ctx, provider, identity, &oauth.OAuthToken{}, "")
		require.NoError(t, err)
		assert.Equal(t, user.Id, existing.Id)
		_, _, err = findOrCreateOAuthUser(ctx, provider, &oauth.OAuthUser{ProviderUserID: "blocked-oauth-identity", Username: "blocked-oauth"}, &oauth.OAuthToken{}, "")
		var denied *model.RegistrationAbuseError
		require.ErrorAs(t, err, &denied)
	})
}

func TestRegistrationAbuseSignedBridge(t *testing.T) {
	setupRegistrationAbuseTest(t)
	oldSecure := common.SessionCookieSecure
	common.SessionCookieSecure = true
	t.Cleanup(func() { common.SessionCookieSecure = oldSecure })
	router := gin.New()
	require.NoError(t, router.SetTrustedProxies(nil))
	router.Use(middleware.RegistrationSource())
	for _, path := range []string{"/api/user/register", "/api/user/login", "/api/admin/other"} {
		router.POST(path, func(c *gin.Context) {
			body, _ := io.ReadAll(c.Request.Body)
			source := registrationSourceFromContext(c)
			c.JSON(200, gin.H{"ip": c.ClientIP(), "body": string(body), "source": source})
		})
	}
	router.GET("/api/status", func(c *gin.Context) { c.JSON(200, gin.H{"source": registrationSourceFromContext(c)}) })
	device := uuid.NewString()
	cookie := common.RegistrationDeviceToken(device)
	request := func() *http.Request {
		r := httptest.NewRequest("POST", "/api/user/register?mode=normal", strings.NewReader(`{"username":"test"}`))
		r.RemoteAddr = "198.51.100.10:1234"
		r.Header.Set("Origin", communityTestOrigin)
		r.AddCookie(&http.Cookie{Name: common.RegistrationDeviceCookie, Value: cookie})
		r.Header.Set("X-Community-Client-IP", "203.0.113.8")
		r.Header.Set("X-Community-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
		r.Header.Set("X-Community-Nonce", strings.ReplaceAll(uuid.NewString(), "-", ""))
		r.Header.Set("X-Forwarded-For", "203.0.113.99")
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		digest := sha256.Sum256(body)
		canonical := strings.Join([]string{"community-account-source-v1", r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("X-Community-Timestamp"), r.Header.Get("X-Community-Nonce"), r.Header.Get("X-Community-Client-IP"), cookie, r.Header.Get("Origin"), hex.EncodeToString(digest[:])}, "\n")
		mac := hmac.New(sha256.New, []byte(communityLotteryCharitySecret))
		_, _ = mac.Write([]byte(canonical))
		r.Header.Set("X-Community-Signature", hex.EncodeToString(mac.Sum(nil)))
		return r
	}
	r := request()
	replay := r.Clone(r.Context())
	replay.Body = io.NopCloser(strings.NewReader(`{"username":"test"}`))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, r)
	require.Equal(t, 200, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "203.0.113.8")
	assert.NotContains(t, response.Body.String(), "203.0.113.99")
	assert.Contains(t, response.Body.String(), device)
	cookies := response.Result().Cookies()
	require.Len(t, cookies, 1)
	assert.True(t, cookies[0].HttpOnly)
	assert.True(t, cookies[0].Secure)
	assert.Equal(t, http.SameSiteLaxMode, cookies[0].SameSite)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, replay)
	assert.Equal(t, 403, response.Code, "assertion replay")
	for name, mutate := range map[string]func(*http.Request){
		"body":   func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`{"username":"changed"}`)) },
		"IP":     func(r *http.Request) { r.Header.Set("X-Community-Client-IP", "203.0.113.9") },
		"query":  func(r *http.Request) { r.URL.RawQuery = "mode=changed" },
		"origin": func(r *http.Request) { r.Header.Set("Origin", "https://other.example") },
		"route":  func(r *http.Request) { r.URL.Path = "/api/admin/other" },
		"expired": func(r *http.Request) {
			r.Header.Set("X-Community-Timestamp", strconv.FormatInt(time.Now().Unix()-120, 10))
		},
		"duplicate": func(r *http.Request) { r.Header.Add("X-Community-Nonce", r.Header.Get("X-Community-Nonce")) },
		"cookie": func(r *http.Request) {
			r.Header.Set("Cookie", common.RegistrationDeviceCookie+"="+common.RegistrationDeviceToken(uuid.NewString()))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := request()
			mutate(r)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, r)
			assert.Equal(t, 403, response.Code, response.Body.String())
		})
	}
	r = httptest.NewRequest("GET", "/api/status", nil)
	r.RemoteAddr = "192.0.2.70:50"
	r.AddCookie(&http.Cookie{Name: common.RegistrationDeviceCookie, Value: cookie})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, r)
	require.Equal(t, 200, response.Code)
	assert.Equal(t, cookie, response.Result().Cookies()[0].Value)
	id, valid := common.ParseRegistrationDeviceToken(cookie)
	assert.True(t, valid)
	assert.Equal(t, device, id)
	_, valid = common.ParseRegistrationDeviceToken(cookie[:len(cookie)-1] + "z")
	assert.False(t, valid)
	t.Setenv("COMMUNITY_LOTTERY_SECRET", "")
	standalone := common.RegistrationDeviceToken(device)
	_, valid = common.ParseRegistrationDeviceToken(standalone)
	assert.True(t, valid)
	_, valid = common.ParseRegistrationDeviceToken(cookie)
	assert.False(t, valid)
}

func TestCommunityCheckinTurnstile(t *testing.T) {
	const origin = "https://members.example"
	const payload = `{"token":"widget-proof","remote_ip":"192.0.2.7"}`
	const route = "/checkin-turnstile?client_id=" + origin
	t.Setenv("COMMUNITY_SSO_ORIGIN", origin)
	t.Setenv("COMMUNITY_LOTTERY_SECRET", communityLotteryCharitySecret)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1})
	enabled, site, secret := common.TurnstileCheckEnabled, common.TurnstileSiteKey, common.TurnstileSecretKey
	redisEnabled, previousClient, transport := common.RedisEnabled, common.RDB, http.DefaultTransport
	common.RedisEnabled, common.RDB = true, client
	common.TurnstileCheckEnabled, common.TurnstileSiteKey, common.TurnstileSecretKey = true, "public-site", "gateway-only"
	t.Cleanup(func() {
		common.TurnstileCheckEnabled, common.TurnstileSiteKey, common.TurnstileSecretKey = enabled, site, secret
		common.RedisEnabled, common.RDB, http.DefaultTransport = redisEnabled, previousClient, transport
		require.NoError(t, client.Close())
	})
	router := gin.New()
	router.GET("/checkin-turnstile", CommunityCheckinTurnstile)
	router.POST("/checkin-turnstile", CommunityCheckinTurnstile)
	call := func(method, path, body, credential string, status int) string {
		t.Helper()
		request := httptest.NewRequest(method, path, strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+credential)
		request.Header.Set("Content-Type", "application/json")
		request.Host = "fake.example"
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		require.Equal(t, status, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotContains(t, w.Body.String(), "gateway-only")
		assert.NotContains(t, w.Body.String(), "widget-proof")
		return w.Body.String()
	}
	var providerReply string
	http.DefaultTransport = emailHTTPTransport(func(req *http.Request) (*http.Response, error) {
		require.NotEmpty(t, providerReply, "local rejection must not consume a challenge")
		require.Equal(t, "https://challenges.cloudflare.com/turnstile/v0/siteverify", req.URL.String())
		require.NoError(t, req.ParseForm())
		assert.Equal(t, url.Values{"secret": {"gateway-only"}, "response": {"widget-proof"}, "remoteip": {"192.0.2.7"}}, req.PostForm)
		_, deadline := req.Context().Deadline()
		assert.True(t, deadline)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(providerReply))}, nil
	})
	for _, method := range []string{"GET", "POST"} {
		call(method, route, payload, "invalid", 401)
		call(method, "/checkin-turnstile?client_id=https://fake.example", payload, communityLotteryCharitySecret, 400)
		call(method, route+"&client_id="+origin, payload, communityLotteryCharitySecret, 400)
	}
	assert.JSONEq(t, `{"success":true,"data":{"ready":true,"site_key":"public-site","client_id":"https://members.example"}}`,
		call("GET", route, "", communityLotteryCharitySecret, 200))
	for _, config := range []struct {
		enabled      bool
		site, secret string
	}{{false, "public-site", "gateway-only"}, {true, "", "gateway-only"}, {true, "public-site", " "}} {
		common.TurnstileCheckEnabled, common.TurnstileSiteKey, common.TurnstileSecretKey = config.enabled, config.site, config.secret
		assert.JSONEq(t, `{"success":true,"data":{"ready":false,"site_key":"","client_id":"https://members.example"}}`,
			call("GET", route, "", communityLotteryCharitySecret, 200))
		call("POST", route, payload, communityLotteryCharitySecret, 503)
	}
	common.TurnstileCheckEnabled, common.TurnstileSiteKey, common.TurnstileSecretKey = true, "public-site", "gateway-only"
	call("POST", route, `{"token":"widget-proof","remote_ip":"no"}`, communityLotteryCharitySecret, 400)
	call("POST", route, payload+"{}", communityLotteryCharitySecret, 400)
	call("POST", route, `{"token":"`+strings.Repeat("x", 4096)+`"}`, communityLotteryCharitySecret, 400)
	const rejected = `{"success":true,"data":{"client_id":"https://members.example","verified":false}}`
	assert.JSONEq(t, rejected, call("POST", route, `{}`, communityLotteryCharitySecret, 200))
	for _, reply := range []string{
		`{"success":true,"hostname":"members.example","action":"registration"}`,
		`{"success":true,"hostname":"fake.example","action":"community_checkin"}`,
		`{"success":true,"hostname":"www.members.example","action":"community_checkin"}`,
		`{"success":false,"error-codes":["timeout-or-duplicate"]}`,
		`{"success":false,"error-codes":["invalid-input-response"]}`,
	} {
		providerReply = reply
		assert.JSONEq(t, rejected, call("POST", route, payload, communityLotteryCharitySecret, 200))
	}
	providerReply = `{"success":false,"error-codes":["invalid-input-secret"]}`
	call("POST", route, payload, communityLotteryCharitySecret, 503)
	assert.Empty(t, server.Keys())
	providerReply = `{"success":true,"hostname":"members.example","action":"community_checkin","error-codes":[]}`
	assert.JSONEq(t, `{"success":true,"data":{"client_id":"https://members.example","verified":true}}`,
		call("POST", route, payload, communityLotteryCharitySecret, 200))
	assert.JSONEq(t, rejected, call("POST", route, payload, communityLotteryCharitySecret, 200))
	server.Close()
	call("POST", route, payload, communityLotteryCharitySecret, 503)
}

func TestRegistrationAbuseHTTPContracts(t *testing.T) {
	db := setupRegistrationAbuseTest(t)
	source := &model.RegistrationSource{DeviceID: uuid.NewString(), IPAddress: "192.0.2.80"}
	admin, err := abuseNewUser(source)
	require.NoError(t, err)
	require.NoError(t, db.Model(admin).Update("role", common.RoleAdminUser).Error)
	member, err := abuseNewUser(source)
	require.NoError(t, err)
	router := gin.New()
	router.GET("/sources", CommunityAbuseSources)
	router.POST("/policy", CommunityAbusePolicy)
	router.GET("/eligibility", CommunityAbuseEligibility)
	call := func(method, path string, body any) *httptest.ResponseRecorder {
		raw, err := common.Marshal(body)
		require.NoError(t, err)
		r := httptest.NewRequest(method, path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+communityLotteryCharitySecret)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	query := url.Values{"client_id": {communityTestOrigin}, "actor_id": {strconv.Itoa(member.Id)}, "kind": {"device"}, "page": {"1"}}
	assert.Equal(t, 403, call("GET", "/sources?"+query.Encode(), nil).Code)
	query.Set("actor_id", strconv.Itoa(admin.Id))
	response := call("GET", "/sources?"+query.Encode(), nil)
	require.Equal(t, 200, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), source.DeviceID)
	assert.Equal(t, 400, call("GET", "/sources?"+query.Encode()+"&page=2", nil).Code)
	payload := map[string]any{"client_id": communityTestOrigin, "actor_id": admin.Id, "kind": "user", "key": strconv.Itoa(member.Id), "action": "block_welfare", "reason": "Confirmed repeated new accounts", "version": 0}
	response = call("POST", "/policy", payload)
	require.Equal(t, 200, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"version":1`)
	assert.Equal(t, 409, call("POST", "/policy", payload).Code)
	for _, reason := range []string{"", strings.Repeat("界", 301), "line\nbreak"} {
		payload["reason"] = reason
		payload["version"] = 1
		assert.Equal(t, 400, call("POST", "/policy", payload).Code)
	}
	eligibility := url.Values{"client_id": {communityTestOrigin}, "user_id": {strconv.Itoa(member.Id)}, "scope": {"checkin"}, "period": {"2026-12-08"}}
	response = call("GET", "/eligibility?"+eligibility.Encode(), nil)
	require.Equal(t, 200, response.Code)
	assert.Contains(t, response.Body.String(), `"allowed":false`)
	eligibility.Set("checkin_signals", "1")
	response = call("GET", "/eligibility?"+eligibility.Encode(), nil)
	require.Equal(t, http.StatusOK, response.Code)
	assert.NotContains(t, response.Body.String(), "checkin_signals")
	body := map[string]any{"client_id": communityTestOrigin, "user_id": member.Id, "reference": "community_lottery_httpcase_0", "amount_cents": 0, "reward_kind": "charity", "validity_hours": 24, "points": 100, "welfare_scope": "checkin", "welfare_period": "2026-12-08"}
	response = communityLotteryRewardCall(t, "/api/community-sso/lottery/charity", body)
	assert.Equal(t, 409, response.Code)
	assert.Contains(t, response.Body.String(), "WELFARE_REVIEW_REQUIRED")
	delete(body, "welfare_period")
	assert.Equal(t, 400, communityLotteryRewardCall(t, "/api/community-sso/lottery/charity", body).Code)
	// Native password registration succeeds even when only the signup bonus is held.
	oldPassword, oldEmail := common.PasswordRegisterEnabled, common.EmailVerificationEnabled
	common.PasswordRegisterEnabled, common.EmailVerificationEnabled = true, false
	t.Cleanup(func() { common.PasswordRegisterEnabled, common.EmailVerificationEnabled = oldPassword, oldEmail })
	registration := gin.New()
	registration.Use(middleware.RegistrationSource())
	registration.POST("/api/user/register", Register)
	raw, err := common.Marshal(map[string]string{"username": "normal-signup", "password": "Test-only-password-2026"})
	require.NoError(t, err)
	request := httptest.NewRequest("POST", "/api/user/register", bytes.NewReader(raw))
	request.RemoteAddr = "192.0.2.80:5000"
	request.AddCookie(&http.Cookie{Name: common.RegistrationDeviceCookie, Value: common.RegistrationDeviceToken(source.DeviceID)})
	response = httptest.NewRecorder()
	registration.ServeHTTP(response, request)
	require.Equal(t, 200, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"success":true`)
	assert.Contains(t, response.Body.String(), "REGISTRATION_BONUS_REVIEW")
	var saved model.User
	require.NoError(t, db.First(&saved, "username = ?", "normal-signup").Error)
	assert.Zero(t, saved.Quota)
	var recorded model.RegistrationAccountSource
	require.NoError(t, db.First(&recorded, "user_id = ?", saved.Id).Error)
	assert.Equal(t, source.DeviceID, recorded.DeviceID)
}

func TestRegistrationAbuseCheckinSignals(t *testing.T) {
	db := setupRegistrationAbuseTest(t)
	bindings := []any{&model.UserOAuthBinding{}, &model.TwoFA{}, &model.PasskeyCredential{}}
	// UserOAuthBinding has a fixed table name, so require an isolated database.
	require.False(t, db.Migrator().HasTable(&model.UserOAuthBinding{}))
	require.NoError(t, db.AutoMigrate(bindings...))
	t.Cleanup(func() { assert.NoError(t, db.Migrator().DropTable(bindings...)) })
	old := common.EmailDomainWhitelist
	common.EmailDomainWhitelist = []string{" Gmail.COM ", "example.org"}
	t.Cleanup(func() { common.EmailDomainWhitelist = old })
	var user model.User
	require.NoError(t, db.First(&user, "username = ?", "historical").Error)
	router := gin.New()
	router.GET("/eligibility", CommunityAbuseEligibility)
	base := "/eligibility?" + url.Values{"client_id": {communityTestOrigin}, "user_id": {strconv.Itoa(user.Id)}, "period": {"2026-12-08"}}.Encode()
	const optIn = "&scope=checkin&checkin_signals=1"
	call := func(query, credential string, status int) map[string]any {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, base+query, nil)
		request.Header.Set("Authorization", "Bearer "+credential)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, request)
		require.Equal(t, status, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.NotContains(t, w.Body.String(), communityLotteryCharitySecret)
		assert.NotContains(t, w.Body.String(), "@")
		var data map[string]any
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &data))
		if status != http.StatusOK || query != optIn {
			assert.NotContains(t, data, "checkin_signals")
			return nil
		}
		require.Equal(t, true, data["allowed"])
		signals, ok := data["checkin_signals"].(map[string]any)
		require.True(t, ok)
		require.Len(t, signals, 3)
		return signals
	}
	call(optIn, "wrong", http.StatusUnauthorized)
	call("&scope=checkin", communityLotteryCharitySecret, http.StatusOK)
	for _, query := range []string{"&scope=lottery&checkin_signals=1", "&scope=checkin&checkin_signals=0", optIn + "&checkin_signals=1"} {
		call(query, communityLotteryCharitySecret, http.StatusBadRequest)
	}
	withEmail := func(email string, outside bool) string {
		t.Helper()
		require.NoError(t, db.Model(&user).Update("email", email).Error)
		signals := call(optIn, communityLotteryCharitySecret, http.StatusOK)
		assert.Equal(t, outside, signals["outside_whitelist"])
		assert.Equal(t, false, signals["unbound"])
		key, ok := signals["mailbox_key"].(string)
		require.True(t, ok)
		require.Regexp(t, "^[a-f0-9]{64}$", key)
		return key
	}
	gmail := withEmail(" Test.User+foo@Gmail.com ", false)
	assert.Equal(t, gmail, withEmail("testuser@googlemail.com", true))
	normal := withEmail("testuser@example.org", false)
	assert.Equal(t, normal, withEmail(" TESTUSER@EXAMPLE.ORG ", false))
	assert.NotEqual(t, normal, withEmail("test.user@example.org", false))
	assert.NotEqual(t, normal, withEmail("testuser+foo@example.org", false))
	assert.NotEqual(t, normal, withEmail("testuser@sub.example.org", true))

	withoutEmail := func(unbound bool) {
		t.Helper()
		assert.Equal(t, map[string]any{"mailbox_key": "", "outside_whitelist": false, "unbound": unbound},
			call(optIn, communityLotteryCharitySecret, http.StatusOK))
	}
	require.NoError(t, db.Model(&user).Updates(map[string]any{"email": "", "password": "password-only"}).Error)
	withoutEmail(true)
	for _, column := range []string{"github_id", "discord_id", "oidc_id", "wechat_id", "telegram_id", "linux_do_id"} {
		require.NoError(t, db.Model(&user).Update(column, "linked").Error)
		withoutEmail(false)
		require.NoError(t, db.Model(&user).Update(column, "").Error)
	}
	// Native QX provisioning can activate a mapping without linking any
	// login identifier. Only the current gateway email is used for risk.
	mapping := model.QXChatIdentity{UserID: user.Id, SourceID: uuid.NewString(), State: model.QXChatIdentityActive}
	require.NoError(t, db.Create(&mapping).Error)
	withoutEmail(true)
	require.NoError(t, db.Model(&mapping).Update("source_email", "linked@outside.example").Error)
	withoutEmail(false)
	require.NoError(t, db.Model(&mapping).Update("state", model.QXChatIdentityPending).Error)
	withoutEmail(true)
	require.NoError(t, db.Delete(&mapping).Error)
	for _, binding := range []any{
		&model.UserOAuthBinding{UserId: user.Id, ProviderId: 1, ProviderUserId: "linked"},
		&model.TwoFA{UserId: user.Id, IsEnabled: true},
		&model.PasskeyCredential{UserID: user.Id, CredentialID: "credential", PublicKey: "key"},
	} {
		require.NoError(t, db.Create(binding).Error)
		withoutEmail(false)
		require.NoError(t, db.Delete(binding).Error)
		withoutEmail(true)
	}
}
