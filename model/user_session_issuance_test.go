package model

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func useSessionIssuanceDatabase(t *testing.T) {
	t.Helper()
	dialect := common.DatabaseType(os.Getenv("TEST_TASK_DB_DIALECT"))
	var driver gorm.Dialector
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		driver = sqlite.Open(filepath.ToSlash(filepath.Join(t.TempDir(), "sessions.db")) + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)")
	case common.DatabaseTypeMySQL:
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	db, err := gorm.Open(driver, &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)
	previousDB, previousType, previousRedis := DB, common.MainDatabaseType(), common.RedisEnabled
	DB, common.RedisEnabled = db, false
	common.SetMainDatabaseType(dialect)
	initCol()
	t.Cleanup(func() {
		DB, common.RedisEnabled = previousDB, previousRedis
		common.SetMainDatabaseType(previousType)
		initCol()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&User{}, &UserSession{}, &AuthFlow{}, &TwoFA{}, &PasskeyCredential{}))
	var version string
	query := "SELECT version()"
	if dialect == common.DatabaseTypeSQLite {
		query = "SELECT sqlite_version()"
	}
	require.NoError(t, db.Raw(query).Scan(&version).Error)
	t.Logf("database: %s %s", dialect, version)
}

func sessionIssuanceUser(t *testing.T) *User {
	t.Helper()
	previousActive, previousIssuance, previousWindow := common.UserSessionActiveLimit, common.UserSessionIssuanceLimit, common.UserSessionIssuanceWindowSeconds
	common.UserSessionActiveLimit, common.UserSessionIssuanceLimit, common.UserSessionIssuanceWindowSeconds = 2, 100, 86400
	user := &User{Username: fmt.Sprintf("session-issuance-%d", time.Now().UnixNano()), AffCode: fmt.Sprintf("si%x", time.Now().UnixNano()),
		Password: "unused", Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Group: "default", AuthVersion: 1}
	require.NoError(t, DB.Create(user).Error)
	t.Cleanup(func() {
		assert.NoError(t, DB.Where("user_id = ?", user.Id).Delete(&UserSession{}).Error)
		assert.NoError(t, DB.Where("user_id = ?", user.Id).Delete(&AuthFlow{}).Error)
		assert.NoError(t, DB.Unscoped().Delete(user).Error)
		common.UserSessionActiveLimit, common.UserSessionIssuanceLimit, common.UserSessionIssuanceWindowSeconds = previousActive, previousIssuance, previousWindow
	})
	return user
}

func TestUserSessionIssuanceDatabaseMatrix(t *testing.T) {
	useSessionIssuanceDatabase(t)
	t.Run("replace only oldest and restore an existing overage", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		now := time.Now().Unix()
		for i := range 3 {
			session := newTestUserSession(fmt.Sprintf("old-%d-%d", user.Id, i), user.Id, now-30+int64(i))
			if i == 0 {
				session.UserAuthVersion++
			}
			require.NoError(t, CreateUserSession(session))
		}
		created := newTestUserSession(fmt.Sprintf("new-%d", user.Id), user.Id, now)
		require.NoError(t, CreateLoginUserSession(created))
		active, err := CountActiveUserSessions(user.Id, now)
		require.NoError(t, err)
		assert.EqualValues(t, 2, active)
		for i := range 3 {
			stored, err := GetUserSessionBySID(fmt.Sprintf("old-%d-%d", user.Id, i))
			require.NoError(t, err)
			if i < 2 {
				assert.Equal(t, UserSessionStatusRevoked, stored.Status)
				assert.Equal(t, "session_limit_replaced", stored.RevokedReason)
			} else {
				assert.Equal(t, UserSessionStatusActive, stored.Status)
			}
		}
		issued, err := CountUserSessionsCreatedSince(user.Id, now-86400)
		require.NoError(t, err)
		assert.EqualValues(t, 4, issued)
	})
	t.Run("issuance limit leaves existing sessions intact", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		common.UserSessionActiveLimit, common.UserSessionIssuanceLimit = 1, 1
		now := time.Now().Unix()
		old := newTestUserSession(fmt.Sprintf("limited-%d", user.Id), user.Id, now-10)
		require.NoError(t, CreateUserSession(old))
		err := CreateLoginUserSession(newTestUserSession(fmt.Sprintf("blocked-%d", user.Id), user.Id, now))
		require.ErrorIs(t, err, ErrUserSessionIssuanceLimit)
		stored, err := GetUserSessionBySID(old.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusActive, stored.Status)
	})
	t.Run("invalid identity never evicts", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		common.UserSessionActiveLimit = 1
		now := time.Now().Unix()
		old := newTestUserSession(fmt.Sprintf("identity-%d", user.Id), user.Id, now-10)
		require.NoError(t, CreateUserSession(old))
		created := newTestUserSession(fmt.Sprintf("wrong-%d", user.Id), user.Id, now)
		created.UserAuthVersion++
		require.ErrorIs(t, CreateLoginUserSession(created), ErrUserSessionInactive)
		created.UserAuthVersion = user.AuthVersion
		require.NoError(t, DB.Model(user).Update("status", common.UserStatusDisabled).Error)
		require.ErrorIs(t, CreateLoginUserSession(created), ErrUserSessionInactive)
		stored, err := GetUserSessionBySID(old.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusActive, stored.Status)
	})
	t.Run("insert failure does not write a deny fence", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		common.UserSessionActiveLimit = 1
		useUserCacheMiniRedis(t)
		old := newTestUserSession(fmt.Sprintf("duplicate-%d", user.Id), user.Id, time.Now().Unix()-10)
		require.NoError(t, CreateUserSession(old))
		duplicate := *old
		require.Error(t, CreateLoginUserSession(&duplicate))
		cached, err := GetUserSessionCached(old.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusActive, cached.Status)
	})
	t.Run("replacement prevents cached session resurrection", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		common.UserSessionActiveLimit = 1
		useUserCacheMiniRedis(t)
		now := time.Now().Unix()
		old := newTestUserSession(fmt.Sprintf("cached-old-%d", user.Id), user.Id, now-10)
		require.NoError(t, CreateUserSession(old))
		_, err := GetUserSessionCached(old.SID)
		require.NoError(t, err)
		delayedEntry, deadline := old.cacheEntry(), userSessionCacheDeadline()
		created := newTestUserSession(fmt.Sprintf("cached-new-%d", user.Id), user.Id, now)
		require.NoError(t, CreateLoginUserSession(created))
		_, err = GetUserSessionCached(old.SID)
		require.ErrorIs(t, err, ErrUserSessionInactive)
		require.ErrorIs(t, writeUserSessionCache(delayedEntry, deadline), ErrUserSessionInactive)
		_, err = GetUserSessionCached(old.SID)
		require.ErrorIs(t, err, ErrUserSessionInactive)
		_, err = GetUserSessionCached(created.SID)
		require.NoError(t, err)
	})
	t.Run("deny fence failure rolls back issuance", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		common.UserSessionActiveLimit = 1
		server := useUserCacheMiniRedis(t)
		now := time.Now().Unix()
		old := newTestUserSession(fmt.Sprintf("fenced-%d", user.Id), user.Id, now-10)
		require.NoError(t, CreateUserSession(old))
		server.SetError("ERR forced cache write failure")
		created := newTestUserSession(fmt.Sprintf("failed-%d", user.Id), user.Id, now)
		require.Error(t, CreateLoginUserSession(created))
		server.SetError("")
		_, err := GetUserSessionBySID(created.SID)
		require.ErrorIs(t, err, gorm.ErrRecordNotFound)
		stored, err := GetUserSessionBySID(old.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusActive, stored.Status)
	})
	t.Run("verification must succeed before replacement and stays single use", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		common.UserSessionActiveLimit = 1
		now := time.Now().Unix()
		old := newTestUserSession(fmt.Sprintf("factor-old-%d", user.Id), user.Id, now-10)
		require.NoError(t, CreateUserSession(old))
		token, _, err := CreateAuthFlow(AuthFlowCreate{Purpose: AuthFlowPurposeLoginVerification, UserId: user.Id, ExpiresAt: time.Now().Add(time.Minute)})
		require.NoError(t, err)
		created := newTestUserSession(fmt.Sprintf("factor-new-%d", user.Id), user.Id, now)
		failure := errors.New("verification failed")
		require.ErrorIs(t, CreateUserSessionFromLoginFlow(token, created, func(*gorm.DB, *AuthFlow, *UserVerificationState) error { return failure }), failure)
		stored, err := GetUserSessionBySID(old.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusActive, stored.Status)
		validate := func(*gorm.DB, *AuthFlow, *UserVerificationState) error { return nil }
		require.NoError(t, CreateUserSessionFromLoginFlow(token, created, validate))
		require.ErrorIs(t, CreateUserSessionFromLoginFlow(token, newTestUserSession(fmt.Sprintf("replay-%d", user.Id), user.Id, now), validate), ErrAuthFlowConsumed)
		stored, err = GetUserSessionBySID(old.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusRevoked, stored.Status)
	})
	t.Run("SSO protects its authorization source", func(t *testing.T) {
		user := sessionIssuanceUser(t)
		now := time.Now().Unix()
		source := newTestUserSession(fmt.Sprintf("sso-source-%d", user.Id), user.Id, now-30)
		other := newTestUserSession(fmt.Sprintf("sso-other-%d", user.Id), user.Id, now-10)
		require.NoError(t, CreateUserSession(source))
		require.NoError(t, CreateUserSession(other))
		identity := AuthSessionIdentity{UserID: user.Id, SessionID: source.SID, UserAuthVersion: 1, SessionVersion: 1}
		verifier := strings.Repeat("s", 43)
		digest := sha256.Sum256([]byte(verifier))
		code, err := CreateStudioGrant(identity, "https://studio.example", base64.RawURLEncoding.EncodeToString(digest[:]), user.Id)
		require.NoError(t, err)
		created := newTestUserSession(fmt.Sprintf("sso-new-%d", user.Id), user.Id, now)
		_, err = ExchangeStudioGrant(code, "https://studio.example", verifier, user.Id, created)
		require.NoError(t, err)
		require.NoError(t, ValidateAuthSessionWithTx(DB, identity))
		stored, err := GetUserSessionBySID(other.SID)
		require.NoError(t, err)
		assert.Equal(t, UserSessionStatusRevoked, stored.Status)
	})
	for _, issuanceLimit := range []int{100, 2} {
		t.Run(fmt.Sprintf("concurrent flows with issuance limit %d", issuanceLimit), func(t *testing.T) {
			user := sessionIssuanceUser(t)
			common.UserSessionActiveLimit = 2
			common.UserSessionIssuanceLimit = issuanceLimit
			now := time.Now().Unix()
			require.NoError(t, CreateUserSession(newTestUserSession(fmt.Sprintf("parallel-old-%d", user.Id), user.Id, now-10)))
			var tokens [2]string
			for i := range tokens {
				token, _, err := CreateAuthFlow(AuthFlowCreate{Purpose: AuthFlowPurposeLoginVerification, UserId: user.Id, ExpiresAt: time.Now().Add(time.Minute)})
				require.NoError(t, err)
				tokens[i] = token
			}
			ready, release := make(chan struct{}, 2), make(chan struct{})
			if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
				name := "test:session_flow_snapshot"
				require.NoError(t, DB.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
					if tx.Statement.Table == "auth_flows" {
						ready <- struct{}{}
						<-release
					}
				}))
				t.Cleanup(func() { assert.NoError(t, DB.Callback().Query().Remove(name)) })
			}
			results := make(chan error, 2)
			for i, token := range tokens {
				go func(i int, token string) {
					results <- CreateUserSessionFromLoginFlow(token, newTestUserSession(fmt.Sprintf("parallel-%d-%d", user.Id, i), user.Id, now),
						func(*gorm.DB, *AuthFlow, *UserVerificationState) error { return nil })
				}(i, token)
			}
			if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
			barrier:
				for range 2 {
					select {
					case <-ready:
					case <-time.After(10 * time.Second):
						t.Error("concurrent flow snapshots did not reach the barrier")
						break barrier
					}
				}
			}
			close(release)
			successes := 0
			for range 2 {
				err := <-results
				if err == nil {
					successes++
				} else if issuanceLimit == 2 {
					assert.ErrorIs(t, err, ErrUserSessionIssuanceLimit)
				} else {
					assert.NoError(t, err)
				}
			}
			if issuanceLimit == 2 {
				assert.Equal(t, 1, successes, "a previous transaction snapshot must not bypass issuance limits")
			} else {
				assert.Equal(t, 2, successes)
			}
			active, err := CountActiveUserSessions(user.Id, now)
			require.NoError(t, err)
			assert.EqualValues(t, 2, active, "active sessions stay within the configured limit")
		})
	}
}
