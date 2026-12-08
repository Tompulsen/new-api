package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestUserUsageLogsDatabaseMatrix(t *testing.T) {
	for _, tc := range []struct {
		kind, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
		{"clickhouse", "AUDIT_CLICKHOUSE_DSN", common.DatabaseTypeClickHouse},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if tc.env != "" && dsn == "" {
				t.Skip(tc.env + " is not configured")
			}
			db, isolatedDSN := newAuditTestDatabase(t, tc.kind, dsn)
			mainDB, mainType := db, tc.typ
			if tc.kind == "clickhouse" {
				mainDB, _ = newAuditTestDatabase(t, "sqlite", "")
				mainType = common.DatabaseTypeSQLite
			}
			useLogExportDatabases(t, mainDB, db, mainType, tc.typ)
			if tc.kind == "clickhouse" {
				previousMaster := common.IsMasterNode
				common.IsMasterNode = true
				t.Cleanup(func() { common.IsMasterNode = previousMaster })
				t.Setenv("LOG_SQL_DSN", isolatedDSN)
				require.NoError(t, model.InitLogDB())
			} else {
				require.NoError(t, db.AutoMigrate(&model.Log{}))
			}
			var version string
			versionQuery := "SELECT version()"
			if tc.kind == "sqlite" {
				versionQuery = "SELECT sqlite_version()"
			}
			require.NoError(t, model.LOG_DB.Raw(versionQuery).Scan(&version).Error)
			t.Logf("log database: %s %s", tc.kind, version)
			now := time.Now().Unix()
			name := "vendor/模型_%&+"
			logs := []model.Log{
				{UserId: 1, Username: "old-name", CreatedAt: now - 10, Type: model.LogTypeConsume, ModelName: name, Quota: 100, PromptTokens: 20, CompletionTokens: 10, RequestId: "first", Other: `{"admin_info":{"secret":"private"}}`},
				{UserId: 1, Username: "new%name", CreatedAt: now - 5, Type: model.LogTypeConsume, ModelName: name, Quota: 30, RequestId: "settlement"},
				{UserId: 1, Username: "new%name", CreatedAt: now, Type: model.LogTypeRefund, ModelName: name, Quota: 40, PromptTokens: 999,
					RequestId: "refund", Other: `{"task_id":"task-public","reason":"private-provider refund reason"}`},
				{UserId: 1, CreatedAt: now - 3, Type: model.LogTypeRefund, ModelName: "refund-only", Quota: 50},
				{UserId: 1, CreatedAt: now - 4, Type: model.LogTypeConsume, ModelName: "", Quota: 0},
				{UserId: 2, Username: "old-name", CreatedAt: now - 1, Type: model.LogTypeConsume, ModelName: name, Quota: 999999},
				{UserId: 1, CreatedAt: now - 11, Type: model.LogTypeConsume, ModelName: name, Quota: 999999},
				{UserId: 1, CreatedAt: now + 1, Type: model.LogTypeConsume, ModelName: name, Quota: 999999},
				{UserId: 1, CreatedAt: now - 1, Type: model.LogTypeTopup, Quota: 999999},
				{UserId: 1, CreatedAt: now - 1, Type: model.LogTypeError, ModelName: name, Quota: 999999, PromptTokens: 999,
					RequestId: "failed", TokenName: "设计团队", UpstreamRequestId: "private-provider-id", Content: "status_code=429, private-provider-details",
					Other: `{"error_code":"private-provider-code","public_extra":"private-provider-data","root_info":{"secret":"private-provider-key"}}`},
				{UserId: 1, CreatedAt: now, Type: model.LogTypeError, ModelName: "error-only", RequestId: "blocked", Other: `{"status_code":403,"error_code":"sensitive_words_detected"}`},
				{UserId: 1, CreatedAt: now, Type: model.LogTypeError, ModelName: "error-only", RequestId: "numeric-code", Other: `{"status_code":418,"error_code":100739}`},
				{UserId: 1, CreatedAt: now, Type: model.LogTypeError, ModelName: "error-only", RequestId: "legacy", Other: "private-provider-legacy"},
				{UserId: 2, CreatedAt: now, Type: model.LogTypeError, ModelName: "another-user"},
			}
			for i := range logs {
				require.NoError(t, model.LOG_DB.Create(&logs[i]).Error)
			}
			query := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-10, now)
			read := func(extra string) map[string]any {
				result := callLogHandler(t, GetUserUsageLogs, 1, common.RoleCommonUser, query+extra)[0]
				require.Equal(t, true, result["success"], result)
				return result["data"].(map[string]any)
			}
			all := read("&page_size=1")
			require.Len(t, all["items"], 1)
			models := all["models"].([]any)
			require.Len(t, models, 3)
			assert.Equal(t, map[string]any{"model_name": name, "consume_quota": float64(130), "refund_quota": float64(40), "consume_records": float64(2), "refund_records": float64(1), "prompt_tokens": float64(20), "completion_tokens": float64(10)}, models[0])
			filtered := read("&model_name=" + url.QueryEscape(name) + "&p=2&page_size=2")
			assert.Equal(t, all["models"], filtered["models"])
			items := filtered["items"].([]any)
			require.Len(t, items, 1)
			assert.Equal(t, "first", items[0].(map[string]any)["request_id"])
			assert.NotContains(t, items[0].(map[string]any)["other"], "private")
			assert.Len(t, read("&model_name=")["items"], 1)
			assert.Empty(t, read("&model_name=nonexistent")["items"])
			assert.Empty(t, read("&p=99")["items"])
			refunded := read("&model_name=" + url.QueryEscape(name))["items"].([]any)[0].(map[string]any)
			require.Equal(t, "refund", refunded["request_id"])
			assert.JSONEq(t, `{"task_id":"task-public","reason":"Task failed"}`, refunded["other"].(string))
			assert.EqualValues(t, 40, refunded["quota"])
			withErrors := func(extra string) map[string]any {
				result := callLogHandler(t, func(c *gin.Context) {
					c.Request.Header.Set("X-Usage-Include-Errors", "true")
					GetUserUsageLogs(c)
				}, 1, common.RoleCommonUser, query+extra)[0]
				require.Equal(t, true, result["success"], result)
				return result["data"].(map[string]any)
			}
			optedIn := withErrors("")
			errorModels := optedIn["models"].([]any)
			require.Len(t, errorModels, 4)
			summary := errorModels[0].(map[string]any)
			assert.EqualValues(t, 1, summary["error_records"])
			delete(summary, "error_records")
			assert.Equal(t, models[0], summary)
			var seen []string
			for _, entry := range optedIn["items"].([]any) {
				item := entry.(map[string]any)
				if item["type"] != float64(model.LogTypeError) {
					continue
				}
				id := item["request_id"].(string)
				seen = append(seen, id)
				assert.Empty(t, item["content"])
				assert.Empty(t, item["other"])
				assert.NotContains(t, item, "upstream_request_id")
				assert.Zero(t, item["quota"])
				assert.Zero(t, item["prompt_tokens"])
				switch id {
				case "failed":
					assert.Equal(t, "设计团队", item["token_name"])
					assert.EqualValues(t, http.StatusTooManyRequests, item["error_status"])
					assert.NotContains(t, item, "error_code")
				case "blocked":
					assert.EqualValues(t, 403, item["error_status"])
					assert.Equal(t, "prompt_blocked", item["error_code"])
				case "legacy":
					assert.EqualValues(t, http.StatusBadGateway, item["error_status"])
					assert.NotContains(t, item, "error_code")
				case "numeric-code":
					assert.EqualValues(t, http.StatusTeapot, item["error_status"])
					assert.NotContains(t, item, "error_code")
				}
			}
			assert.ElementsMatch(t, []string{"failed", "blocked", "legacy", "numeric-code"}, seen)
			require.Len(t, withErrors("&model_name=error-only&page_size=1&p=2")["items"], 1)
			for _, invalid := range []string{"&p=0", "&p=1000001", "&page_size=-1", "&page_size=101", "&user_id=2", "&model_name=a&model_name=b", "&model_name=%00"} {
				result := callLogHandler(t, GetUserUsageLogs, 1, common.RoleCommonUser, query+invalid)[0]
				assert.Equal(t, false, result["success"], invalid)
			}
			modelNames := []string{"gpt-case", "GPT-case", "gpt-case ", "modele", "modèle"}
			for i, modelName := range modelNames {
				require.NoError(t, model.LOG_DB.Create(&model.Log{UserId: 1, CreatedAt: now, Type: model.LogTypeConsume, ModelName: modelName, Quota: i + 1}).Error)
			}
			for i, modelName := range modelNames {
				result := read("&model_name=" + url.QueryEscape(modelName))
				require.Len(t, result["models"], 3+len(modelNames), "model IDs must not merge under database collation")
				entries := result["items"].([]any)
				require.Len(t, entries, 1, modelName)
				assert.Equal(t, modelName, entries[0].(map[string]any)["model_name"])
				assert.EqualValues(t, i+1, entries[0].(map[string]any)["quota"])
				for _, summary := range result["models"].([]any) {
					row := summary.(map[string]any)
					if row["model_name"] == modelName {
						assert.EqualValues(t, i+1, row["consume_quota"])
					}
				}
			}
		})
	}
}

// callLogHandler runs a log handler as the given user and returns the JSON
// lines of the response.
func callLogHandler(t *testing.T, handler gin.HandlerFunc, userId int, role int, query string) []map[string]any {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/log?"+query, nil)
	ctx.Set("id", userId)
	ctx.Set("role", role)
	handler(ctx)
	var lines []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(recorder.Body.String()), "\n") {
		var value map[string]any
		require.NoError(t, common.UnmarshalJsonStr(line, &value))
		lines = append(lines, value)
	}
	return lines
}

func exportedRequestIds(lines []map[string]any) []any {
	ids := make([]any, 0, len(lines))
	for _, line := range lines[:len(lines)-1] {
		ids = append(ids, line["request_id"])
	}
	return ids
}

// seedExportLogs stores logs of two users: three in the last hour and one
// from 400 days ago.
func seedExportLogs(t *testing.T, mainDB *gorm.DB, logDB *gorm.DB, now int64) {
	t.Helper()
	require.NoError(t, mainDB.Create(&model.Channel{Id: 9, Name: "primary"}).Error)
	logs := []model.Log{
		{UserId: 1, Username: "alice", CreatedAt: now - 3600, Type: model.LogTypeConsume, ModelName: "gpt-a", ChannelId: 9, Quota: 10,
			RequestId: "a-1", UpstreamRequestId: "private-stream-id", Other: `{"admin_info":{"use_channel":["9"]},"stream_status":{"status":"error","end_reason":"eof","error_count":1,"end_error":"private-stream-diagnostic","errors":["private-stream-frame"],"error_code":"private-code"}}`},
		{UserId: 2, Username: "bob", CreatedAt: now - 1800, Type: model.LogTypeConsume, ModelName: "gpt-b", ChannelId: 9, Quota: 20, RequestId: "b-1"},
		{UserId: 1, Username: "alice", CreatedAt: now - 60, Type: model.LogTypeError, ModelName: "gpt-a", TokenId: 17, ChannelId: 9,
			RequestId: "a-2", UpstreamRequestId: "upstream-private-id", Content: "status_code=400, upstream-private-reason",
			Other: `{"error_code":"content_policy_violation","content_parts":[{"key":"upstream-private-details"}],"root_info":{"trace":"private-root-trace"}}`},
		{UserId: 1, Username: "alice", CreatedAt: now - 400*24*3600, Type: model.LogTypeConsume, ModelName: "gpt-a", RequestId: "a-old"},
	}
	for i := range logs {
		require.NoError(t, logDB.Create(&logs[i]).Error)
	}
}

func useLogExportDatabases(t *testing.T, mainDB *gorm.DB, logDB *gorm.DB, mainType common.DatabaseType, logType common.DatabaseType) {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(mainType, logType)
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory
	})
}

func TestLogExportDatabaseMatrix(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previousMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = previousMaster })
	for _, tc := range []struct {
		kind, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "AUDIT_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "AUDIT_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
		{"clickhouse", "AUDIT_CLICKHOUSE_DSN", common.DatabaseTypeClickHouse},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if tc.env != "" && dsn == "" {
				t.Skip(tc.env + " is not configured")
			}
			db, isolatedDSN := newAuditTestDatabase(t, tc.kind, dsn)
			mainDB, mainType := db, tc.typ
			if tc.kind == "clickhouse" {
				mainDB, _ = newAuditTestDatabase(t, "sqlite", "")
				mainType = common.DatabaseTypeSQLite
			}
			useLogExportDatabases(t, mainDB, db, mainType, tc.typ)
			require.NoError(t, mainDB.AutoMigrate(&model.Channel{}))
			if tc.kind == "postgres" {
				// Upgrade a store that already contains pre-classification records.
				require.NoError(t, db.AutoMigrate(&model.Log{}))
				require.NoError(t, db.Create(&model.Log{Type: model.LogTypeTopup, RequestId: "before-upgrade", Other: legacyRewardMetadata}).Error)
			}
			if tc.kind == "clickhouse" || tc.kind == "postgres" {
				t.Setenv("LOG_SQL_DSN", isolatedDSN)
				require.NoError(t, model.InitLogDB())
				connection, err := model.LOG_DB.DB()
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, connection.Close()) })
				if tc.kind == "postgres" {
					// The same migration is safe when a shared log DB is reopened.
					t.Setenv("LOG_SQL_DSN", "")
					require.NoError(t, model.InitLogDB())
					rows, total, err := model.GetAllLogs(model.LogFilter{Type: model.LogTypeCommunityReward, RequestId: "before-upgrade"}, 0, 10)
					require.NoError(t, err)
					require.EqualValues(t, 1, total)
					require.Len(t, rows, 1)
					assert.Equal(t, model.LogTypeCommunityReward, rows[0].Type)
				}
			} else {
				require.NoError(t, db.AutoMigrate(&model.Log{}))
			}
			versionSQL := "SELECT version()"
			if tc.kind == "sqlite" {
				versionSQL = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, model.LOG_DB.Raw(versionSQL).Scan(&version).Error)
			t.Logf("log database: %s %s", tc.kind, version)
			now := time.Now().Unix()
			seedExportLogs(t, mainDB, model.LOG_DB, now)
			query := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-2*24*3600, now+3600)

			listed := callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, query)[0]
			require.Equal(t, true, listed["success"])
			assert.EqualValues(t, 2, listed["data"].(map[string]any)["total"])
			userError := listed["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
			assert.Equal(t, "a-2", userError["request_id"])
			assert.NotContains(t, userError, "upstream_request_id")
			assert.NotContains(t, userError["content"], "upstream-private")
			assert.Contains(t, userError["content"], "status_code=400, ")
			assert.JSONEq(t, `{"status_code":400,"error_code":"prompt_blocked","content_parts":[{"key":"status_code={{status}}, The request was blocked by the content policy.","params":{"status":400}}]}`, userError["other"].(string))
			tokenRows, err := model.GetLogByTokenId(17)
			require.NoError(t, err)
			require.Len(t, tokenRows, 1)
			assert.Equal(t, userError["content"], tokenRows[0].Content)
			assert.Equal(t, userError["other"], tokenRows[0].Other)
			assert.Empty(t, tokenRows[0].UpstreamRequestId)
			listed = callLogHandler(t, GetAllLogs, 3, common.RoleAdminUser, query+"&username=alice")[0]
			require.Equal(t, true, listed["success"])
			assert.EqualValues(t, 2, listed["data"].(map[string]any)["total"])
			adminError := listed["data"].(map[string]any)["items"].([]any)[0].(map[string]any)
			assert.Equal(t, "status_code=400, upstream-private-reason", adminError["content"])
			assert.Equal(t, "upstream-private-id", adminError["upstream_request_id"])
			assert.Contains(t, adminError["other"], "upstream-private-details")
			assert.NotContains(t, adminError["other"], "private-root-trace")

			own := callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, query)
			require.Len(t, own, 3)
			assert.Equal(t, userError, own[0])
			assert.Equal(t, []any{"a-2", "a-1"}, exportedRequestIds(own))
			assert.Equal(t, map[string]any{"success": true, "message": "", "data": map[string]any{"count": float64(2)}}, own[2])
			assert.Equal(t, float64(1), own[0]["id"], "user exports carry list positions, not row ids")
			assert.Empty(t, own[1]["channel_name"])
			assert.JSONEq(t, `{"stream_status":{"status":"error","end_reason":"eof","error_count":1}}`, own[1]["other"].(string))
			assert.NotContains(t, own[1], "upstream_request_id")

			all := callLogHandler(t, ExportAllLogs, 3, common.RoleAdminUser, query+"&model_name=gpt-%25")
			require.Len(t, all, 4)
			assert.Equal(t, adminError["content"], all[0]["content"])
			assert.Equal(t, adminError["upstream_request_id"], all[0]["upstream_request_id"])
			assert.Equal(t, []any{"a-2", "b-1", "a-1"}, exportedRequestIds(all))
			assert.Equal(t, "primary", all[2]["channel_name"])
			assert.Contains(t, all[2]["other"], "admin_info")
			assert.Contains(t, all[2]["other"], "private-stream-diagnostic")
			assert.Contains(t, all[2]["other"], "private-stream-frame")
			assert.Equal(t, "private-stream-id", all[2]["upstream_request_id"])
			assert.Equal(t, true, all[3]["success"])
			t.Run("community_rewards", func(t *testing.T) { checkCommunityRewardLogHistory(t, now) })
		})
	}
}

const legacyRewardMetadata = `{"admin_info":{"payment_method":"community_lottery","callback_payment_method":"community_lottery"}}`

func checkCommunityRewardLogHistory(t *testing.T, now int64) {
	t.Helper()
	const legacy = legacyRewardMetadata
	const privateToken = 501
	fixtures := []struct {
		id    string
		typ   int
		other string
	}{
		{"old", model.LogTypeTopup, legacy},
		{"new", model.LogTypeCommunityReward, `{"trade_no":"draw_42","points":"617"}`},
		{"escaped", model.LogTypeTopup, strings.ReplaceAll(legacy, "community_lottery", `\u0063ommunity_lottery`)},
		{"partial", model.LogTypeTopup, `{"admin_info":{"payment_method":"community_lottery"}}`},
		{"invalid", model.LogTypeTopup, legacy + " trailing garbage"},
		{"case", model.LogTypeTopup, strings.Replace(legacy, "payment_method", "PAYMENT_METHOD", 1)},
		{"gateway", model.LogTypeTopup, strings.Replace(legacy, "community_lottery", "stripe", 1)},
		{"value-case", model.LogTypeTopup, strings.Replace(legacy, "community_lottery", "COMMUNITY_LOTTERY", 1)},
		{"nested", model.LogTypeTopup, `{"example":` + legacy + `}`},
		{"empty", model.LogTypeTopup, ""},
	}
	const owner = 501
	base := now - 120
	for i, f := range fixtures {
		require.NoError(t, model.LOG_DB.Create(&model.Log{UserId: owner, Username: "reward-owner", TokenId: privateToken, CreatedAt: base + int64(i), Type: f.typ, Other: f.other, RequestId: f.id}).Error)
	}
	require.NoError(t, model.LOG_DB.Create(&model.Log{UserId: owner + 1, CreatedAt: base, Type: model.LogTypeCommunityReward, RequestId: "other-owner"}).Error)
	require.NoError(t, model.LOG_DB.Create(&model.Log{UserId: owner, Username: "reward-owner", CreatedAt: base - 1, Type: model.LogTypeTopup, Other: legacy, RequestId: "outside"}).Error)
	rangeQuery := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", base, now)
	rewardIDs := []any{"escaped", "new", "old"}
	topupIDs := []any{"empty", "nested", "value-case", "gateway", "case", "invalid", "partial"}
	checkPublic := func(other string) {
		t.Helper()
		if other != "" {
			var fields map[string]any
			require.NoError(t, common.UnmarshalJsonStr(other, &fields))
			assert.NotContains(t, fields, "admin_info")
		}
	}
	for _, access := range []struct {
		list, export gin.HandlerFunc
		id, role     int
		extra        string
	}{
		{GetUserLogs, ExportUserLogs, owner, common.RoleCommonUser, ""},
		{GetAllLogs, ExportAllLogs, owner + 2, common.RoleAdminUser, "&username=reward-owner"},
	} {
		query := rangeQuery + access.extra
		for _, category := range []struct {
			typ int
			ids []any
		}{{model.LogTypeCommunityReward, rewardIDs}, {model.LogTypeTopup, topupIDs}} {
			filter := query + fmt.Sprintf("&type=%d", category.typ)
			page := callLogHandler(t, access.list, access.id, access.role, filter+"&page_size=1&p=2")[0]
			require.Equal(t, true, page["success"], page)
			data := page["data"].(map[string]any)
			require.EqualValues(t, len(category.ids), data["total"])
			items := data["items"].([]any)
			require.Len(t, items, 1)
			assert.Equal(t, category.ids[1], items[0].(map[string]any)["request_id"])
			lines := callLogHandler(t, access.export, access.id, access.role, filter)
			require.Equal(t, category.ids, exportedRequestIds(lines))
			for _, row := range lines[:len(lines)-1] {
				assert.EqualValues(t, category.typ, row["type"])
				if access.role == common.RoleCommonUser {
					checkPublic(row["other"].(string))
				}
			}
		}
		unfiltered := callLogHandler(t, access.export, access.id, access.role, query+"&request_id=old")
		require.Len(t, unfiltered, 2)
		assert.EqualValues(t, model.LogTypeCommunityReward, unfiltered[0]["type"])
	}
	tokenLogs, err := model.GetLogByTokenId(privateToken)
	require.NoError(t, err)
	require.Len(t, tokenLogs, len(fixtures))
	for _, row := range tokenLogs {
		if row.RequestId == "old" || row.RequestId == "escaped" || row.RequestId == "new" {
			assert.Equal(t, model.LogTypeCommunityReward, row.Type)
		} else {
			assert.Equal(t, model.LogTypeTopup, row.Type)
		}
		checkPublic(row.Other)
	}
	var stored int
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", "old").Pluck("type", &stored).Error)
	assert.Equal(t, model.LogTypeTopup, stored)
}

func TestLogExportRules(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, _ := newAuditTestDatabase(t, "sqlite", "")
	useLogExportDatabases(t, db, db, common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Log{}, &model.QuotaData{}))
	now := time.Now().Unix()
	seedExportLogs(t, db, db, now)
	logSetting := operation_setting.GetLogSetting()
	previousSetting := *logSetting
	t.Cleanup(func() { *logSetting = previousSetting })
	recent := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-2*24*3600, now)
	tooLong := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-366*24*3600, now)

	t.Run("time range", func(t *testing.T) {
		rejected := callLogHandler(t, ExportAllLogs, 3, common.RoleAdminUser, tooLong)
		require.Len(t, rejected, 1)
		assert.Equal(t, false, rejected[0]["success"])
		assert.Equal(t, "The time range cannot exceed {{days}} days", rejected[0]["message_key"])
		assert.Equal(t, map[string]any{"days": float64(365)}, rejected[0]["message_params"])

		assert.Equal(t, false, callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, tooLong)[0]["success"])
		assert.Equal(t, false, callLogHandler(t, GetLogsSelfStat, 1, common.RoleCommonUser, tooLong)[0]["success"])
		assert.Equal(t, true, callLogHandler(t, GetUserLogs, 3, common.RoleAdminUser, tooLong)[0]["success"], "administrators search their own logs without a limit")

		// The dashboard follows the same range instead of its old one-month limit.
		fortyDays := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d", now-40*24*3600, now)
		for _, handler := range []gin.HandlerFunc{GetUserQuotaDates, GetUserFlowQuotaDates} {
			assert.Equal(t, "The time range cannot exceed {{days}} days", callLogHandler(t, handler, 1, common.RoleCommonUser, tooLong)[0]["message_key"])
			assert.Equal(t, true, callLogHandler(t, handler, 1, common.RoleCommonUser, fortyDays)[0]["success"])
		}

		// Without a start, a user's search reaches back the whole range.
		listed := callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, "")[0]
		assert.Equal(t, true, listed["success"])
		assert.EqualValues(t, 2, listed["data"].(map[string]any)["total"])

		logSetting.MaxRangeDays = 400
		assert.Equal(t, true, callLogHandler(t, GetUserLogs, 1, common.RoleCommonUser, tooLong)[0]["success"])
		logSetting.MaxRangeDays = previousSetting.MaxRangeDays
	})

	t.Run("user export switch", func(t *testing.T) {
		logSetting.UserExportEnabled = false
		t.Cleanup(func() { logSetting.UserExportEnabled = previousSetting.UserExportEnabled })
		disabled := callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, recent)
		require.Len(t, disabled, 1)
		assert.Equal(t, "Log export is disabled", disabled[0]["message_key"])
		assert.Equal(t, true, callLogHandler(t, ExportUserLogs, 3, common.RoleAdminUser, recent)[0]["success"], "administrators export their own logs even when users cannot")
	})

	t.Run("one export per user", func(t *testing.T) {
		release, ok, err := service.AcquireLogExportLock(1)
		require.NoError(t, err)
		require.True(t, ok)
		busy := callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, recent)
		require.Len(t, busy, 1)
		assert.Equal(t, "Another log export is running. Try again after it finishes.", busy[0]["message_key"])
		other := callLogHandler(t, ExportUserLogs, 2, common.RoleCommonUser, recent)
		assert.Equal(t, true, other[len(other)-1]["success"], "other users are not blocked")
		release()
		assert.Len(t, callLogHandler(t, ExportUserLogs, 1, common.RoleCommonUser, recent), 3)
	})
}

func TestAcquireLogExportLock(t *testing.T) {
	for _, useRedis := range []bool{false, true} {
		t.Run(fmt.Sprintf("redis=%v", useRedis), func(t *testing.T) {
			previousRedis, previousClient := common.RedisEnabled, common.RDB
			common.RedisEnabled = useRedis
			if useRedis {
				server := miniredis.RunT(t)
				common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr()})
				require.NoError(t, common.RDB.Ping(context.Background()).Err())
			}
			t.Cleanup(func() { common.RedisEnabled, common.RDB = previousRedis, previousClient })

			release, ok, err := service.AcquireLogExportLock(1)
			require.NoError(t, err)
			require.True(t, ok)
			_, ok, err = service.AcquireLogExportLock(1)
			require.NoError(t, err)
			assert.False(t, ok, "a second export of the same user must wait")
			releaseOther, ok, err := service.AcquireLogExportLock(2)
			require.NoError(t, err)
			assert.True(t, ok)
			releaseOther()
			release()
			releaseAgain, ok, err := service.AcquireLogExportLock(1)
			require.NoError(t, err)
			assert.True(t, ok, "a finished export frees the user")
			releaseAgain()
		})
	}
}
