package relay

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupRelayChannelDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB := model.DB
	previousType := common.MainDatabaseType()
	previousCache := common.MemoryCacheEnabled
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.Channel{}))
	model.DB = database
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.MemoryCacheEnabled = false
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.MemoryCacheEnabled = previousCache
		require.NoError(t, sqlDB.Close())
	})
	return database
}

func TestRealtimeFetchAppliesChannelHeaderOverrides(t *testing.T) {
	database := setupRelayChannelDB(t)
	service.InitHttpClient()
	requests := make(chan *http.Request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Clone(r.Context())
		_, _ = w.Write([]byte(`{"name":"operations/task-1","done":false}`))
	}))
	t.Cleanup(server.Close)
	headerOverride := `{"X-API-Key":"{api_key}"}`
	channel := &model.Channel{
		Name: "realtime-header-override", Type: constant.ChannelTypeGemini,
		Key: "channel-key", BaseURL: &server.URL, HeaderOverride: &headerOverride,
	}
	require.NoError(t, database.Create(channel).Error)
	task := &model.Task{
		TaskID: "public-task", ChannelId: channel.Id,
		Status: model.TaskStatusInProgress, Progress: "50%",
		PrivateData: model.TaskPrivateData{
			Key: "saved-key", UpstreamTaskID: base64.RawURLEncoding.EncodeToString([]byte("operations/task-1")),
		},
	}

	tryRealtimeFetch(nil, task, true)

	require.Len(t, requests, 1)
	request := <-requests
	assert.Equal(t, "/v1beta/operations/task-1", request.URL.Path)
	assert.Equal(t, "saved-key", request.Header.Get("X-API-Key"))
	assert.Equal(t, "saved-key", request.Header.Get("X-Goog-Api-Key"))
}

func TestRealtimeFetchRefundsTaskItFindsFailed(t *testing.T) {
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Task{}, &model.User{}, &model.Log{}))
	previousLogDB := model.LOG_DB
	previousFactory := service.GetTaskAdaptorFunc
	previousRedis := common.RedisEnabled
	model.LOG_DB = database
	common.RedisEnabled = false
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor {
		if adaptor := GetTaskAdaptor(platform); adaptor != nil {
			return adaptor
		}
		return nil
	}
	t.Cleanup(func() {
		model.LOG_DB = previousLogDB
		service.GetTaskAdaptorFunc = previousFactory
		common.RedisEnabled = previousRedis
	})
	service.InitHttpClient()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"name":"operations/task-1","done":true,"error":{"code":3,"message":"blocked by safety"}}`))
	}))
	t.Cleanup(server.Close)
	channel := &model.Channel{Name: "realtime-refund", Type: constant.ChannelTypeGemini, Key: "channel-key", BaseURL: &server.URL}
	require.NoError(t, database.Create(channel).Error)
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "realtime-owner", Quota: 100}).Error)
	task := &model.Task{
		TaskID: "public-task", Platform: constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeGemini)),
		UserId: 7, ChannelId: channel.Id, Quota: 1000,
		Status: model.TaskStatusInProgress, Progress: "50%",
		PrivateData: model.TaskPrivateData{
			Key: "channel-key", UpstreamTaskID: base64.RawURLEncoding.EncodeToString([]byte("operations/task-1")),
		},
	}
	require.NoError(t, database.Create(task).Error)

	tryRealtimeFetch(nil, task, true)

	var stored model.Task
	require.NoError(t, database.First(&stored, task.ID).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), stored.Status)
	assert.Equal(t, "blocked by safety", stored.FailReason)
	assert.Zero(t, stored.Quota, "the failed task is refunded")
	var user model.User
	require.NoError(t, database.First(&user, 7).Error)
	assert.Equal(t, 1100, user.Quota)
}

func TestApplyChannelPinPreservesOriginTasksAndRetryMode(t *testing.T) {
	database := setupRelayChannelDB(t)
	channel := &model.Channel{Name: "origin-channel", Key: "sk-test", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeDoubaoVideo}
	require.NoError(t, database.Create(channel).Error)
	originTask := &model.Task{
		TaskID: "task-lock", ChannelId: channel.Id, Action: "text_to_video", Status: model.TaskStatusSuccess,
		PrivateData: model.TaskPrivateData{UpstreamTaskID: "upstream-task-lock"},
		Data:        []byte(`{"id":"upstream-task-lock"}`),
	}

	for _, tc := range []struct {
		name     string
		tokenPin bool
		apply    func(*gin.Context, *relaycommon.RelayInfo) *dto.TaskError
	}{
		{name: "origin affinity", apply: ApplyOriginTaskAffinity},
		{name: "same channel retry", apply: ApplyChannelPin},
		{name: "token pin suppresses channel lock", tokenPin: true, apply: ApplyChannelPin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			common.SetContextKey(c, constant.ContextKeyOriginTasks, []*model.Task{originTask})
			constraints := service.GetChannelConstraints(c)
			constraints.AddPin(dto.ChannelPin{ChannelId: channel.Id, Source: dto.PinSourceOriginTask, Rank: dto.PinRankOriginTask, RetryMode: dto.PinRetrySameChannel})
			if tc.tokenPin {
				constraints.AddPin(dto.ChannelPin{ChannelId: channel.Id, Source: dto.PinSourceToken, Rank: dto.PinRankToken, RetryMode: dto.PinRetrySingleAttempt})
			}
			info := &relaycommon.RelayInfo{TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
			require.Nil(t, tc.apply(c, info))
			if tc.tokenPin {
				assert.Nil(t, info.LockedChannel)
			} else {
				locked, ok := info.LockedChannel.(*model.Channel)
				require.True(t, ok)
				require.NotNil(t, locked)
				assert.Equal(t, channel.Id, locked.Id)
			}
			require.Len(t, info.OriginTasks, 1)
			assert.Equal(t, "task-lock", info.OriginTasks[0].TaskID)
			assert.Equal(t, "upstream-task-lock", info.OriginTasks[0].UpstreamTaskID)
			assert.Equal(t, "text_to_video", info.OriginTasks[0].Action)
			assert.Equal(t, string(model.TaskStatusSuccess), info.OriginTasks[0].Status)
			assert.Equal(t, []byte(originTask.Data), info.OriginTasks[0].Data)
		})
	}
}

func TestTaskModel2DtoNormalizesLegacyAction(t *testing.T) {
	task := &model.Task{Action: "firstTailGenerate"}

	dtoTask := TaskModel2Dto(task)

	assert.Equal(t, constant.TaskActionFirstTailToVideo, dtoTask.Action)
	assert.Equal(t, "firstTailGenerate", task.Action)
}

const mappingOrderSubmitPlugin = `
export const meta = {apiVersion:1,key:"maporder",name:"Map Order",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl+"/submit", method:"POST", body:{upstreamModel: ctx.upstreamModel, model: ctx.model}, action:"text_to_video"};
}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://provider.example"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`

const mappingOrderRewritePlugin = `
export const meta = {apiVersion:1,key:"maporder-rw",name:"Map Order RW",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl+"/submit", method:"POST", body:{upstreamModel: ctx.upstreamModel}, rewriteModel:"rewritten"};
}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://provider.example"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`

func pinMappingOrderPlugin(t *testing.T, c *gin.Context, source string) {
	t.Helper()
	plugin, err := pluginruntime.NewRegistry().Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
}

func newTaskSubmitContext(t *testing.T, originalModel, mapping string) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	require.NoError(t, i18n.Init())
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", nil)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, originalModel)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.example")
	if mapping != "" {
		c.Set("model_mapping", mapping)
	}
	c.Set("task_request", map[string]any{"prompt": "p"})
	return c, &relaycommon.RelayInfo{TaskRelayInfo: &relaycommon.TaskRelayInfo{}}
}

func TestRelayTaskSubmitMapsBeforeValidateWhenOriginSet(t *testing.T) {
	const mapping = `{"alias-model":"mid-model","mid-model":"declared-model"}`

	c, info := newTaskSubmitContext(t, "alias-model", mapping)
	pinMappingOrderPlugin(t, c, mappingOrderSubmitPlugin)
	info.OriginModelName = "alias-model"

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, "alias-model", info.OriginModelName)
	assert.Equal(t, "declared-model", info.UpstreamModelName)
	assert.True(t, info.IsModelMapped)
}

func TestRelayTaskSubmitDeclaredNameWithoutMappingIsUnchanged(t *testing.T) {
	c, info := newTaskSubmitContext(t, "declared-model", "")
	pinMappingOrderPlugin(t, c, mappingOrderSubmitPlugin)
	info.OriginModelName = "declared-model"

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, "declared-model", info.OriginModelName)
	assert.Equal(t, "declared-model", info.UpstreamModelName)
	assert.False(t, info.IsModelMapped)
}

func TestRelayTaskSubmitDoesNotApplyMappingTwice(t *testing.T) {
	c, info := newTaskSubmitContext(t, "alias-model", `{"alias-model":"declared-model"}`)
	pinMappingOrderPlugin(t, c, mappingOrderRewritePlugin)
	info.OriginModelName = "alias-model"

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, "rewritten", info.UpstreamModelName, "late mapping would overwrite rewriteModel with the chain tail")
	assert.Equal(t, "alias-model", info.OriginModelName)
}

func TestRelayTaskSubmitEmptyOriginKeepsLateMapping(t *testing.T) {
	plugin, err := pluginruntime.NewRegistry().Register(mappingOrderSubmitPlugin, pluginruntime.Options{})
	require.NoError(t, err)
	synthesized := service.CoverTaskActionToModelName(constant.TaskPlatform(plugin.Meta.Key), "text_to_video")
	c, info := newTaskSubmitContext(t, "pre-validate-upstream",
		`{"pre-validate-upstream":"should-not-apply-early","`+synthesized+`":"legacy-tail"}`)
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
	info.OriginModelName = ""

	_, taskErr := RelayTaskSubmit(c, info)
	require.NotNil(t, taskErr)
	assert.Equal(t, "model_price_error", taskErr.Code)
	assert.Equal(t, synthesized, info.OriginModelName)
	assert.Equal(t, "legacy-tail", info.UpstreamModelName)
	assert.True(t, info.IsModelMapped)
}

const billingFallbackPlugin = `
export const meta = {apiVersion:1,key:"bill-fallback",name:"Bill Fallback",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) {
  return {url: ctx.baseUrl+"/submit", method:"POST", body:{upstreamModel: ctx.upstreamModel, model: ctx.model}, action:"text_to_video"};
}
export function parseSubmitResponse(){return {taskId:"1"};}
export function buildQueryRequest(){return {url:"https://provider.example"};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`

func saveBillingConfig(t *testing.T) {
	t.Helper()
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
}

func TestRelayTaskSubmitAliasBillingIdentityAndExprFallback(t *testing.T) {
	const mapping = `{"alias-model":"declared-model"}`
	const aliasExpr = `tier("alias", 2)`
	const tailExpr = `tier("tail", 3)`
	const legacyExpr = `tier("legacy", u("old_units") * 2)`

	tests := []struct {
		name       string
		modes      map[string]string
		exprs      map[string]string
		wantTiered bool
		wantExpr   string
		source     string
	}{
		{
			name:       "alias own tiered wins",
			modes:      map[string]string{"alias-model": "tiered_expr", "declared-model": "tiered_expr"},
			exprs:      map[string]string{"alias-model": aliasExpr, "declared-model": tailExpr},
			wantTiered: true,
			wantExpr:   aliasExpr,
		},
		{
			name:       "fallback uses tail expr",
			modes:      map[string]string{"declared-model": "tiered_expr"},
			exprs:      map[string]string{"declared-model": tailExpr},
			wantTiered: true,
			wantExpr:   tailExpr,
		},
		{
			name:       "stored expression keeps running after schema narrows",
			modes:      map[string]string{"declared-model": "tiered_expr"},
			exprs:      map[string]string{"declared-model": legacyExpr},
			wantTiered: true,
			wantExpr:   legacyExpr,
			source: strings.Replace(billingFallbackPlugin, `fetchMode:"per_task"`, `fetchMode:"per_task", usageSchema:{old_units:{type:"number",unit:"count"}}, usageProfiles:[{models:["declared-model"],schema:{seconds:{type:"number",unit:"second"}}}]`, 1) + `
export function extractUsage(){return {old_units:2};}
`,
		},
		{
			name:       "neither tiered uses ordinary pricing",
			wantTiered: false,
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			saveBillingConfig(t)
			if len(testCase.modes) > 0 {
				modeJSON, marshalErr := common.Marshal(testCase.modes)
				require.NoError(t, marshalErr)
				exprJSON, marshalErr := common.Marshal(testCase.exprs)
				require.NoError(t, marshalErr)
				require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
					"billing_setting.billing_mode": string(modeJSON),
					"billing_setting.billing_expr": string(exprJSON),
				}))
				if testCase.wantExpr == aliasExpr {
					require.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("alias-model"))
				} else {
					require.Equal(t, billing_setting.BillingModeRatio, billing_setting.GetBillingMode("alias-model"))
					require.Equal(t, billing_setting.BillingModeTieredExpr, billing_setting.GetBillingMode("declared-model"))
				}
			}

			c, info := newTaskSubmitContext(t, "alias-model", mapping)
			c.Set("group", "default")
			info.UserGroup = "default"
			info.UsingGroup = "default"
			source := testCase.source
			if source == "" {
				source = billingFallbackPlugin
			}
			pinMappingOrderPlugin(t, c, source)
			info.OriginModelName = "alias-model"

			_, taskErr := RelayTaskSubmit(c, info)
			require.NotNil(t, taskErr)
			assert.Equal(t, "alias-model", info.OriginModelName)
			assert.Equal(t, "declared-model", info.UpstreamModelName)
			assert.True(t, info.IsModelMapped)

			task := model.InitTask(constant.TaskPlatform("bill-fallback"), info)
			assert.Equal(t, "alias-model", task.Properties.OriginModelName)
			assert.Equal(t, "declared-model", task.Properties.UpstreamModelName)

			if testCase.wantTiered {
				require.NotNil(t, info.TieredBillingSnapshot, "submission error: %+v", taskErr)
				assert.Equal(t, "alias-model", info.TieredBillingSnapshot.ModelName)
				assert.Equal(t, testCase.wantExpr, info.TieredBillingSnapshot.ExprString)
				assert.Equal(t, billingexpr.ExprHashString(testCase.wantExpr), info.TieredBillingSnapshot.ExprHash)
				assert.NotEqual(t, "model_price_error", taskErr.Code)
				if testCase.wantExpr == legacyExpr {
					assert.Equal(t, 4*common.QuotaPerUnit, info.TieredBillingSnapshot.EstimatedQuotaBeforeGroup)
				}
			} else {
				assert.Nil(t, info.TieredBillingSnapshot)
				assert.Equal(t, "model_price_error", taskErr.Code)
			}
		})
	}
}

func TestSharedTaskBillingExpressionSelectionAndFrozenSettlement(t *testing.T) {
	const baseExpr = `tier("base", u("seconds") * 2)`
	const alphaExpr = `tier("alpha", u("seconds") * 3)`
	const betaExpr = `tier("beta", u("credits") * 5)`
	const aliasExpr = `tier("alias", u("credits") * 7)`
	for _, tc := range []struct {
		name, plugin, model, mapping, modelExpr, mode, wantExpr string
		variants                                                map[string]string
		wantPriceError, profiled                                bool
	}{
		{name: "executing plugin override", plugin: "billing-beta", model: "declared-model", modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-alpha::declared-model": alphaExpr, "billing-beta::declared-model": betaExpr}, wantExpr: betaExpr},
		{name: "override ignores model mode", plugin: "billing-beta", model: "declared-model", modelExpr: baseExpr, mode: "ratio", variants: map[string]string{"billing-beta::declared-model": betaExpr}, wantExpr: betaExpr},
		{name: "model expression fallback", plugin: "billing-alpha", model: "declared-model", modelExpr: baseExpr, mode: "tiered_expr", wantExpr: baseExpr},
		{name: "alias override precedes mapped override", plugin: "billing-beta", model: "alias-model", mapping: `{"alias-model":"declared-model"}`, modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-beta::declared-model": betaExpr, "billing-beta::alias-model": aliasExpr}, wantExpr: aliasExpr},
		{name: "mapped override precedes model fallback", plugin: "billing-beta", model: "alias-model", mapping: `{"alias-model":"declared-model"}`, modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-beta::declared-model": betaExpr}, wantExpr: betaExpr},
		{name: "unconfigured plugin cannot use another schema", plugin: "billing-beta", model: "declared-model", modelExpr: baseExpr, mode: "tiered_expr", wantPriceError: true},
		{name: "missing usage in skipped branch remains incompatible", plugin: "billing-beta", model: "declared-model", modelExpr: `true ? tier("free", 0) : tier("missing", u("seconds"))`, mode: "tiered_expr", wantPriceError: true},
		{name: "fixed pricing is still rejected", plugin: "billing-beta", model: "declared-model", variants: map[string]string{"billing-beta::declared-model": `tier("fixed", fixed(1))`}, wantPriceError: true},
		{name: "endpoint mapping keeps the declared profile", plugin: "billing-beta", model: "declared-model", mapping: `{"declared-model":"ep-endpoint"}`, modelExpr: baseExpr, mode: "tiered_expr", variants: map[string]string{"billing-beta::declared-model": betaExpr}, wantExpr: betaExpr, profiled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			registry := pluginruntime.NewRegistry()
			for _, spec := range []struct{ key, field, unit string }{{"billing-alpha", "seconds", "second"}, {"billing-beta", "credits", "credit"}} {
				source := strings.ReplaceAll(billingFallbackPlugin, "bill-fallback", spec.key)
				schema := `usageSchema:{` + spec.field + `:{type:"number",unit:"` + spec.unit + `"}}`
				if tc.profiled && spec.key == "billing-beta" {
					// The endpoint ID is undeclared, so only the declared model's profile carries this schema.
					schema = `usageSchema:{seconds:{type:"number",unit:"second"}},usageProfiles:[{models:["declared-model"],schema:{` + spec.field + `:{type:"number",unit:"` + spec.unit + `"}}}]`
				}
				source = strings.Replace(source, `fetchMode:"per_task"`, `fetchMode:"per_task",`+schema, 1)
				source += `export function extractUsage(){return {` + spec.field + `:2};}`
				_, err := registry.Register(source, pluginruntime.Options{})
				require.NoError(t, err)
			}
			variants := tc.variants
			if variants == nil {
				variants = map[string]string{}
			}
			rawVariants, err := common.Marshal(variants)
			require.NoError(t, err)
			modes, err := common.Marshal(map[string]string{"declared-model": tc.mode})
			require.NoError(t, err)
			expressions, err := common.Marshal(map[string]string{"declared-model": tc.modelExpr})
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				billing_setting.PluginBillingExprOption: string(rawVariants), "billing_setting.billing_mode": string(modes), "billing_setting.billing_expr": string(expressions),
			}))
			c, info := newTaskSubmitContext(t, tc.model, tc.mapping)
			c.Set("group", "default")
			c.Set("task_plugin_key", tc.plugin)
			info.UserGroup = "default"
			info.UsingGroup = "default"
			info.OriginModelName = tc.model
			plugin, ok := registry.Generation().Get(tc.plugin)
			require.True(t, ok)
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			_, taskErr := RelayTaskSubmit(c, info)
			require.NotNil(t, taskErr) // This fixture stops at reservation, before upstream submission.
			if tc.wantPriceError {
				assert.Equal(t, "model_price_error", taskErr.Code)
				assert.Nil(t, info.TieredBillingSnapshot)
				return
			}
			require.NotNil(t, info.TieredBillingSnapshot, "submission error: %+v", taskErr)
			assert.Equal(t, tc.wantExpr, info.TieredBillingSnapshot.ExprString)
			assert.NotEqual(t, "model_price_error", taskErr.Code)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{billing_setting.PluginBillingExprOption: `{}`, "billing_setting.billing_expr": `{}`}))
			field := "seconds"
			if tc.plugin == "billing-beta" {
				field = "credits"
			}
			result, usage, err := service.EvaluateTaskCompletionUsage(info.TieredBillingSnapshot, map[string]any{field: float64(4)})
			require.NoError(t, err)
			assert.Equal(t, float64(4), usage[field])
			assert.Equal(t, float64(2), info.TieredBillingSnapshot.UsageFacts[field])
			assert.Equal(t, 2*info.TieredBillingSnapshot.EstimatedQuotaAfterGroup, result.ActualQuotaAfterGroup)
			assert.Equal(t, tc.wantExpr, info.TieredBillingSnapshot.ExprString)
		})
	}
}

func TestSharedEndpointBillingKeepsOrdinaryAndPluginPricesSeparate(t *testing.T) {
	require.NoError(t, i18n.Init())
	const taskExpr = `tier("images", u("image_count") * 0.05)`
	const ordinaryExpr = `tier("images", fixed(0.04)) * image_count`
	savedPrices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices)) })
	for _, tc := range []struct {
		name, expression, override          string
		ordinaryQuota, taskQuota, taskFinal int
		wantError                           string
		alias, shared, legacy               bool
	}{
		{name: "task usage price is rejected by ordinary relay", expression: taskExpr, taskQuota: 50000, taskFinal: 75000, wantError: "task usage expression"},
		{name: "enum fallback cannot silently bill zero", expression: `u("output_image_type") == "2k" ? tier("2k", u("image_count") * 0.08) : tier("1k", 0.04)`, taskQuota: 20000, taskFinal: 20000, wantError: "task usage expression"},
		{name: "unselected usage branch is rejected", expression: `true ? tier("flat", 0.04) : tier("images", u("image_count"))`, taskQuota: 20000, taskFinal: 20000, wantError: "task usage expression"},
		{name: "dynamic usage key is rejected", expression: `tier("images", u(u("unit")) * 0.05)`, taskQuota: 50000, taskFinal: 75000, wantError: "task usage expression"},
		{name: "plain task USD price is ambiguous", expression: `tier("flat", 0.04)`, taskQuota: 20000, taskFinal: 20000, wantError: "shares its billing expression"},
		{name: "alias retains task USD price", expression: `tier("flat", 0.04)`, taskQuota: 20000, taskFinal: 20000, wantError: "shares its billing expression", alias: true},
		{name: "per image relay and plugin overrides", expression: ordinaryExpr, override: taskExpr, ordinaryQuota: 40000, taskQuota: 50000, taskFinal: 75000},
		{name: "mapped plugin override", expression: ordinaryExpr, override: taskExpr, ordinaryQuota: 40000, taskQuota: 50000, taskFinal: 75000, alias: true},
		{name: "token relay and plugin overrides", expression: `tier("tokens", p * 2)`, override: taskExpr, ordinaryQuota: 1000, taskQuota: 50000, taskFinal: 75000},
		{name: "ordinary constant has ordinary units with plugin override", expression: `tier("flat", 80000)`, override: taskExpr, ordinaryQuota: 40000, taskQuota: 50000, taskFinal: 75000},
		{name: "another plugin still inherits task USD units", expression: `tier("flat", 0.04)`, override: taskExpr, taskQuota: 50000, taskFinal: 75000, wantError: "shares its billing expression", shared: true},
		{name: "legacy per image pricing stays shared", ordinaryQuota: 40000, taskQuota: 40000, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			name, mapping, mappedModel := "declared-model", "", ""
			if tc.alias {
				name, mapping, mappedModel = "alias-model", `{"alias-model":"declared-model"}`, "declared-model"
			}
			mode := billing_setting.BillingModeTieredExpr
			if tc.legacy {
				mode = billing_setting.BillingModeRatio
			}
			variants := map[string]string{}
			if tc.override != "" {
				variants["bill-fallback::declared-model"] = tc.override
			}
			modes, err := common.Marshal(map[string]string{name: mode})
			require.NoError(t, err)
			expressions, err := common.Marshal(map[string]string{name: tc.expression})
			require.NoError(t, err)
			overrides, err := common.Marshal(variants)
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode": string(modes), "billing_setting.billing_expr": string(expressions),
				billing_setting.PluginBillingExprOption: string(overrides), "group_ratio_setting.group_ratio": `{"default":1}`,
			}))
			prices, err := common.Marshal(map[string]float64{name: 0.04})
			require.NoError(t, err)
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(string(prices)))
			registry := pluginruntime.NewRegistry()
			source := strings.Replace(billingFallbackPlugin, `fetchMode:"per_task"`, `fetchMode:"per_task",usageSchema:{image_count:{type:"number",unit:"count",description:"Image generation unit price"},output_image_type:{enum:["1k","2k"]},unit:{enum:["image_count"]}}`, 1)
			source += `export function extractUsage(){return {image_count:2,output_image_type:"1k",unit:"image_count"};}`
			plugin, err := registry.Register(source, pluginruntime.Options{})
			require.NoError(t, err)
			candidates := []pluginruntime.ProtocolBinding{{Plugin: plugin}}
			if tc.shared {
				other, err := registry.Register(strings.ReplaceAll(source, "bill-fallback", "other-images"), pluginruntime.Options{})
				require.NoError(t, err)
				candidates = append(candidates, pluginruntime.ProtocolBinding{Plugin: other})
			}
			ordinaryContext, _ := gin.CreateTestContext(httptest.NewRecorder())
			ordinaryContext.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", nil)
			ordinaryContext.Request.Header.Set("Accept-Language", "en")
			ordinaryContext.Set(pluginruntime.ContextKeyRelayEndpoint, pluginruntime.PinnedEndpoint{Generation: registry.Generation(), Model: name, MappedModel: mappedModel, Candidates: candidates})
			ordinary := &relaycommon.RelayInfo{
				OriginModelName: name, UserGroup: "default", UsingGroup: "default", RelayFormat: kittypes.RelayFormatOpenAIImage,
				Request: &kitdto.ImageRequest{Model: name, N: common.GetPointer(uint(2))}, BillingRequestInput: &billingexpr.RequestInput{},
			}
			ordinaryPrice, err := helper.ModelPriceHelper(ordinaryContext, ordinary, 1000, &kittypes.TokenCountMeta{})
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				assert.Nil(t, ordinary.TieredBillingSnapshot)
				assert.Nil(t, ordinary.Billing, "pricing must fail before reservation")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.ordinaryQuota, ordinaryPrice.QuotaToPreConsume)
			}

			pluginContext, task := newTaskSubmitContext(t, name, mapping)
			pluginContext.Set("group", "default")
			pluginContext.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			task.OriginModelName, task.UserGroup, task.UsingGroup = name, "default", "default"
			_, taskErr := RelayTaskSubmit(pluginContext, task)
			require.NotNil(t, taskErr) // This fixture stops at reservation, before upstream submission.
			assert.NotEqual(t, "model_price_error", taskErr.Code)
			assert.Equal(t, tc.taskQuota, task.PriceData.Quota)
			if tc.legacy {
				assert.Nil(t, task.TieredBillingSnapshot)
				assert.Nil(t, ordinary.TieredBillingSnapshot)
				return
			}
			require.NotNil(t, task.TieredBillingSnapshot)
			assert.True(t, task.TieredBillingSnapshot.TaskUsageBilling)
			// Updating live prices must not change either in-flight meter.
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_expr": `{}`, billing_setting.PluginBillingExprOption: `{}`,
			}))
			settlement, _, err := service.EvaluateTaskCompletionUsage(task.TieredBillingSnapshot, map[string]any{"image_count": float64(3)})
			require.NoError(t, err)
			assert.Equal(t, tc.taskFinal, settlement.ActualQuotaAfterGroup)
			if tc.wantError != "" {
				return
			}
			require.NotNil(t, ordinary.TieredBillingSnapshot)
			assert.False(t, ordinary.TieredBillingSnapshot.TaskUsageBilling)
			settlement, err = billingexpr.ComputeTieredQuotaWithRequest(ordinary.TieredBillingSnapshot, billingexpr.TokenParams{P: 1000, Len: 1000}, *ordinary.BillingRequestInput)
			require.NoError(t, err)
			assert.Equal(t, tc.ordinaryQuota, settlement.ActualQuotaAfterGroup)
		})
	}
}

// One plugin serves a model on chat paths and as a task. The model-level price
// prices both only when it is per call or reads usage facts; otherwise tasks
// need the plugin's own price. Chat request quantities (token counts, bare
// image_count) never price a task, for any model.
func TestRelayTaskSubmitPricesModelsAPluginAlsoRelays(t *testing.T) {
	require.NoError(t, i18n.Init())
	const chatRoute = `[{incoming_path:"/v1/chat/completions",upstream_path:"/v1/chat/completions"}]`
	const tokenExpr = `tier("tokens", p * 2 + c * 8)`
	const usageExpr = `tier("seconds", u("seconds") * 0.3)`
	const notConfigured = "Model declared-model has no task price for plugin bill-fallback"
	savedPrices, savedRatios := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatios))
	})
	for _, tc := range []struct {
		name, relay, price, ratio, expr, override string
		// The chat side is checked when chatQuota or chatErr is set.
		chatQuota         int
		chatErr           string
		taskErr, taskExpr string
		taskQuota         int
	}{
		{name: "per-call price prices chat and tasks", relay: chatRoute, price: "0.04", chatQuota: 20000, taskQuota: 40000},
		{name: "token ratio alone leaves tasks unpriced", relay: chatRoute, ratio: "10", chatQuota: 10000, taskErr: notConfigured},
		{name: "token expression is the chat price", relay: chatRoute, expr: tokenExpr, chatQuota: 1000, taskErr: notConfigured},
		{name: "constant expression is the chat price", relay: chatRoute, expr: `tier("flat", 0.04)`, taskErr: notConfigured},
		{name: "usage expression prices tasks only", relay: chatRoute, expr: usageExpr, chatErr: "task usage expression", taskExpr: usageExpr, taskQuota: 300000},
		{name: "plugin price splits a chat price", relay: chatRoute, expr: tokenExpr, override: usageExpr, chatQuota: 1000, taskExpr: usageExpr, taskQuota: 300000},
		{name: "plugin price splits a token ratio", relay: chatRoute, ratio: "10", override: usageExpr, taskExpr: usageExpr, taskQuota: 300000},
		{name: "plugin price reading token counts is rejected", expr: usageExpr, override: `tier("tokens", p * 2 + u("seconds"))`, taskErr: notConfigured},
		{name: "task model token expression no longer bills zero", expr: tokenExpr, taskErr: notConfigured},
		// image_count is the chat request's image count: a task would read 1.
		{name: "task model image count expression no longer bills one image", expr: `tier("images", image_count * 0.04)`, taskErr: notConfigured},
		{name: "plugin price reading image count is rejected", expr: usageExpr, override: `tier("images", image_count * 0.04 + u("seconds"))`, taskErr: notConfigured},
		{name: "task model token ratio keeps the legacy per-call price", ratio: "10", taskQuota: 5000000},
		{name: "task model constant expression is a task price", expr: `tier("flat", 0.04)`, taskExpr: `tier("flat", 0.04)`, taskQuota: 20000},
		{name: "model list route does not relay the model", relay: `[{incoming_path:"/v1/models",upstream_path:"/v1/models"}]`, ratio: "10", taskQuota: 5000000},
		{name: "route for other models does not relay this one", relay: `[{incoming_path:"/v1/chat/completions",upstream_path:"/v1/chat/completions",models:["other-model"]}]`, expr: `tier("flat", 0.04)`, taskExpr: `tier("flat", 0.04)`, taskQuota: 20000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			modes, expressions, overrides := map[string]string{}, map[string]string{}, map[string]string{}
			if tc.expr != "" {
				modes["declared-model"], expressions["declared-model"] = billing_setting.BillingModeTieredExpr, tc.expr
			}
			if tc.override != "" {
				overrides["bill-fallback::declared-model"] = tc.override
			}
			options := map[string]string{"group_ratio_setting.group_ratio": `{"default":1}`}
			for key, value := range map[string]map[string]string{"billing_setting.billing_mode": modes, "billing_setting.billing_expr": expressions, billing_setting.PluginBillingExprOption: overrides} {
				encoded, err := common.Marshal(value)
				require.NoError(t, err)
				options[key] = string(encoded)
			}
			require.NoError(t, config.GlobalConfig.LoadFromDB(options))
			prices, ratios := `{}`, `{}`
			if tc.price != "" {
				prices = `{"declared-model":` + tc.price + `}`
			}
			if tc.ratio != "" {
				ratios = `{"declared-model":` + tc.ratio + `}`
			}
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
			require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratios))
			meta := `fetchMode:"per_task",usageSchema:{seconds:{type:"number",unit:"second"}}`
			if tc.relay != "" {
				meta += `,relay:` + tc.relay
			}
			source := strings.Replace(billingFallbackPlugin, `fetchMode:"per_task"`, meta, 1) + `export function extractUsage(){return {seconds:2};}`
			registry := pluginruntime.NewRegistry()
			plugin, err := registry.Register(source, pluginruntime.Options{})
			require.NoError(t, err)

			if tc.chatQuota != 0 || tc.chatErr != "" {
				chatContext, _ := gin.CreateTestContext(httptest.NewRecorder())
				chatContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				chatContext.Request.Header.Set("Accept-Language", "en")
				chat := &relaycommon.RelayInfo{
					OriginModelName: "declared-model", UserGroup: "default", UsingGroup: "default", RelayFormat: kittypes.RelayFormatOpenAI,
					Request: &kitdto.GeneralOpenAIRequest{Model: "declared-model"}, BillingRequestInput: &billingexpr.RequestInput{},
				}
				chatPrice, err := helper.ModelPriceHelper(chatContext, chat, 1000, &kittypes.TokenCountMeta{})
				if tc.chatErr != "" {
					require.ErrorContains(t, err, tc.chatErr)
				} else {
					require.NoError(t, err)
					assert.Equal(t, tc.chatQuota, chatPrice.QuotaToPreConsume)
				}
			}

			c, info := newTaskSubmitContext(t, "declared-model", "")
			c.Request.Header.Set("Accept-Language", "en")
			c.Set("group", "default")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			info.OriginModelName, info.UserGroup, info.UsingGroup = "declared-model", "default", "default"
			_, taskErr := RelayTaskSubmit(c, info)
			require.NotNil(t, taskErr) // This fixture stops at reservation, before upstream submission.
			if tc.taskErr != "" {
				assert.Equal(t, "model_price_error", taskErr.Code)
				assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
				assert.Contains(t, taskErr.Message, tc.taskErr)
				assert.Nil(t, info.TieredBillingSnapshot)
				return
			}
			assert.NotEqual(t, "model_price_error", taskErr.Code, "submission error: %+v", taskErr)
			assert.Equal(t, tc.taskQuota, info.PriceData.Quota)
			if tc.taskExpr == "" {
				assert.Nil(t, info.TieredBillingSnapshot)
				return
			}
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, tc.taskExpr, info.TieredBillingSnapshot.ExprString)
		})
	}
}

// Issue #7478: task APIs answer 201 Created or 202 Accepted on submission.
// Every 2xx must reach parseSubmitResponse; only other statuses are upstream
// failures that keep the upstream status and body.
func TestRelayTaskSubmitAcceptsAnySuccessfulUpstreamStatus(t *testing.T) {
	service.InitHttpClient()
	const source = `
export const meta = {apiVersion:1,key:"status-echo",name:"Status Echo",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task"};
export function buildSubmitRequest(ctx) { return {url: ctx.baseUrl+"/submit", method:"POST", body:{model: ctx.model}, action:"text_to_video"}; }
export function parseSubmitResponse(ctx, response) { return {taskId: response.body.id, taskData: {status: response.statusCode}}; }
export function buildQueryRequest(ctx) { return {url: ctx.baseUrl+"/query"}; }
export function parseTaskResult() { return {status:"SUCCESS"}; }
`
	for _, tc := range []struct {
		status   int
		wantCode string
	}{
		{status: http.StatusOK},
		{status: http.StatusCreated},
		{status: http.StatusAccepted},
		{status: http.StatusBadRequest, wantCode: "fail_to_fetch_task"},
		{status: http.StatusBadGateway, wantCode: "fail_to_fetch_task"},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			saveBillingConfig(t)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				"billing_setting.billing_mode": `{"declared-model":"tiered_expr"}`,
				"billing_setting.billing_expr": `{"declared-model":"tier(\"flat\", 3)"}`,
			}))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"id":"job-42","message":"upstream body"}`))
			}))
			defer server.Close()

			c, info := newTaskSubmitContext(t, "declared-model", "")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			c.Set("group", "default")
			info.UserGroup, info.UsingGroup = "default", "default"
			info.OriginModelName = "declared-model"
			// An existing reservation stands in for the wallet so the fixture reaches the upstream call.
			info.Billing = &imageReservation{limit: 1 << 30}
			pinMappingOrderPlugin(t, c, source)

			result, taskErr := RelayTaskSubmit(c, info)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Equal(t, tc.status, taskErr.StatusCode)
				assert.Contains(t, taskErr.Message, "upstream body")
				assert.Nil(t, result)
				return
			}
			require.Nil(t, taskErr, "submission error: %+v", taskErr)
			require.NotNil(t, result)
			assert.Equal(t, "job-42", result.UpstreamTaskID)
			assert.JSONEq(t, `{"status":`+strconv.Itoa(tc.status)+`}`, string(result.TaskData))
		})
	}
}

// A retry prices the plugin it lands on from scratch and holds that price
// before the upstream sees the request. Plugin A fails upstream on the first
// attempt; the retry runs on plugin B, pinned the way
// SetupContextForSelectedChannel pins another candidate plugin's channel.
func TestRelayTaskSubmitRetryRepricesAndReservesBeforeUpstream(t *testing.T) {
	service.InitHttpClient()
	const source = `
export const meta = {apiVersion:1,key:"KEY",name:"KEY",version:"1.0.0",author:{name:"Test"},models:["declared-model"],fetchMode:"per_task",usageSchema:{seconds:{type:"number",unit:"second",description:"Video generation unit price"}}};
export function buildSubmitRequest(ctx) { return {url: ctx.baseUrl+"/submit", method:"POST", body:{model: ctx.model}, action:"text_to_video"}; }
export function parseSubmitResponse(ctx, response) { return {taskId: response.body.id}; }
export function buildQueryRequest(ctx) { return {url: ctx.baseUrl+"/query"}; }
export function parseTaskResult() { return {status:"SUCCESS"}; }
export function extractUsage() { return {seconds:2}; }
`
	pricier := map[string]string{"retry-a::declared-model": `tier("a", u("seconds") * 0.05)`, "retry-b::declared-model": `tier("b", u("seconds") * 0.4)`}
	for _, tc := range []struct {
		name, perCallPrice, wantCode string
		expressions                  map[string]string
		wallet, wantQuota            int
		wantSubmitted                []string
	}{
		{name: "per-call plugin drops the previous expression", expressions: map[string]string{"retry-a::declared-model": `tier("a", u("seconds") * 0.02)`}, perCallPrice: `{"declared-model":0.04}`, wallet: 1 << 30, wantQuota: 40000, wantSubmitted: []string{"a", "b"}},
		{name: "pricier plugin is held before submission", expressions: pricier, perCallPrice: `{}`, wallet: 1 << 30, wantQuota: 400000, wantSubmitted: []string{"a", "b"}},
		{name: "unaffordable plugin is never submitted", expressions: pricier, perCallPrice: `{}`, wallet: 100000, wantCode: "insufficient_user_quota", wantSubmitted: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saveBillingConfig(t)
			savedPrices := ratio_setting.ModelPrice2JSONString()
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrices)) })
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(tc.perCallPrice))
			expressions, err := common.Marshal(tc.expressions)
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				billing_setting.PluginBillingExprOption: string(expressions),
				"billing_setting.billing_mode":          `{}`,
				"billing_setting.billing_expr":          `{}`,
				"group_ratio_setting.group_ratio":       `{"default":1}`,
			}))
			registry := pluginruntime.NewRegistry()
			for _, key := range []string{"retry-a", "retry-b"} {
				_, err := registry.Register(strings.ReplaceAll(source, "KEY", key), pluginruntime.Options{})
				require.NoError(t, err)
			}
			// The fake stands in for the session the first attempt created; its
			// limit is the most the wallet can hold.
			billing := &imageReservation{limit: tc.wallet}
			var submitted []string
			var heldAtSubmit []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt, _, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
				submitted = append(submitted, attempt)
				heldAtSubmit = append(heldAtSubmit, billing.held)
				w.Header().Set("Content-Type", "application/json")
				if attempt == "a" {
					w.WriteHeader(http.StatusInternalServerError)
				}
				_, _ = w.Write([]byte(`{"id":"job-` + attempt + `"}`))
			}))
			defer server.Close()

			c, info := newTaskSubmitContext(t, "declared-model", "")
			c.Set("group", "default")
			info.UserGroup, info.UsingGroup, info.OriginModelName = "default", "default", "declared-model"
			info.Billing = billing
			var result *TaskSubmitResult
			var taskErr *dto.TaskError
			for _, attempt := range []string{"a", "b"} {
				plugin, ok := registry.Generation().Get("retry-" + attempt)
				require.True(t, ok)
				c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
				c.Set("task_plugin_key", plugin.Meta.Key)
				common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL+"/"+attempt)
				result, taskErr = RelayTaskSubmit(c, info)
				if attempt == "a" {
					require.NotNil(t, taskErr)
					require.Equal(t, http.StatusInternalServerError, taskErr.StatusCode, "the first attempt fails upstream and is retried")
				}
			}

			require.Equal(t, tc.wantSubmitted, submitted)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
				return
			}
			require.Nil(t, taskErr, "submission error: %+v", taskErr)
			assert.Equal(t, tc.wantQuota, result.Quota)
			assert.Equal(t, tc.wantQuota, heldAtSubmit[1], "plugin B must not see the request before its price is held")
			if tc.perCallPrice != `{}` {
				assert.Nil(t, info.TieredBillingSnapshot, "a per-call plugin must not settle with the previous plugin's expression")
				return
			}
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, tc.expressions["retry-b::declared-model"], info.TieredBillingSnapshot.ExprString)
		})
	}
}

func TestRelayTaskSubmitJSONVideoReservesBeforeUpload(t *testing.T) {
	setupRelayChannelDB(t)
	saveBillingConfig(t)
	service.InitHttpClient()
	source, err := plugins.Source("sora")
	require.NoError(t, err)
	registry := pluginruntime.NewRegistry()
	plugin, err := registry.RegisterFactory(source, pluginruntime.Options{Key: "sora"})
	require.NoError(t, err)
	previousRegistry := pluginruntime.DefaultRegistry
	pluginruntime.DefaultRegistry = registry
	t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		billing_setting.PluginBillingExprOption: `{"sora::sora-2":"tier(\"base\", u(\"seconds\") * 0.1)"}`,
		"group_ratio_setting.group_ratio":       `{"default":1}`,
	}))
	image := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 24)...)
	for _, tc := range []struct {
		name, wantCode string
		wallet         int
		uploadStatus   int
		wantUploads    int
	}{
		{name: "insufficient funds prevent upload", wallet: 0, uploadStatus: 200, wantCode: "insufficient_user_quota"},
		{name: "upload rejection prevents generation", wallet: 1 << 30, uploadStatus: 400, wantUploads: 1, wantCode: "video_reference_upload_failed"},
		{name: "paid reservation precedes upload and one generation", wallet: 1 << 30, uploadStatus: 200, wantUploads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billing := &imageReservation{limit: tc.wallet}
			uploads, generations := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Greater(t, billing.held, 0, "upstream I/O requires a reservation")
				if r.URL.Path == "/v1/files" {
					uploads++
					w.WriteHeader(tc.uploadStatus)
					_, _ = w.Write([]byte(`{"url":"https://cdn.example/reference.png"}`))
					return
				}
				assert.Equal(t, "/v1/videos", r.URL.Path)
				generations++
				_, _ = w.Write([]byte(`{"id":"upstream-video"}`))
			}))
			defer server.Close()
			c, info := newTaskSubmitContext(t, "sora-2", "")
			c.Set("task_request", map[string]any{
				"prompt": "waves", "seconds": 6, "resolution": "720p",
				"images": []any{"data:" + "image/png;base64," + base64.StdEncoding.EncodeToString(image)},
			})
			c.Set("channel_type", constant.ChannelTypeOpenAI)
			c.Set("group", "default")
			c.Set("task_plugin_key", "sora")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, kitdto.ChannelSettings{VideoRequestFormat: "json"})
			info.OriginModelName, info.UserGroup, info.UsingGroup = "sora-2", "default", "default"
			info.Billing = billing
			result, taskErr := RelayTaskSubmit(c, info)
			assert.Equal(t, tc.wantUploads, uploads)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Zero(t, generations)
				assert.Nil(t, result)
				if tc.wantCode == "video_reference_upload_failed" {
					assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
				}
				return
			}
			require.Nil(t, taskErr, "%+v", taskErr)
			require.NotNil(t, result)
			assert.Equal(t, 1, generations)
			assert.Equal(t, 300000, billing.held)
			assert.Equal(t, billing.held, result.Quota)
		})
	}
}

func TestRelayTaskSubmitAsyncImageReservesBeforeSubmissionAndNeverReplays(t *testing.T) {
	setupRelayChannelDB(t)
	saveBillingConfig(t)
	service.InitHttpClient()
	previousQuota := common.QuotaPerUnit
	common.QuotaPerUnit = 500000
	t.Cleanup(func() { common.QuotaPerUnit = previousQuota })
	source, err := plugins.Source("async-image")
	require.NoError(t, err)
	registry := pluginruntime.NewRegistry()
	plugin, err := registry.RegisterFactory(source, pluginruntime.Options{Key: "async-image"})
	require.NoError(t, err)
	previousRegistry := pluginruntime.DefaultRegistry
	pluginruntime.DefaultRegistry = registry
	t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		billing_setting.PluginBillingExprOption: `{"async-image::custom-image-model":"tier(\"base\", u(\"image_count\") * 0.1)"}`,
		"group_ratio_setting.group_ratio":       `{"default":1}`,
	}))
	for _, tc := range []struct {
		name, reply, code string
		wallet, status    int
		noRetry           bool
	}{
		{"insufficient funds prevent submission", "", "insufficient_user_quota", 0, 0, false},
		{"accepted task keeps the reservation for completion", `{"task_no":"upstream-original"}`, "", 1000000, 202, false},
		{"missing task ID cannot trigger another paid submit", `{}`, "plugin_submit_response_failed", 1000000, 202, true},
		{"upstream timeout cannot trigger another paid submit", `{"error":"timeout"}`, "fail_to_fetch_task", 1000000, 504, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billing := &imageReservation{limit: tc.wallet}
			posts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				posts++
				assert.Equal(t, 100000, billing.held, "reserve both images before contacting the upstream")
				assert.Equal(t, "/v1/images/generations", r.URL.Path)
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				var request map[string]any
				require.NoError(t, common.Unmarshal(body, &request))
				assert.Equal(t, "custom-image-model", request["model"])
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.reply))
			}))
			defer server.Close()
			stored := &model.Channel{Type: constant.ChannelTypeTaskPlugin, Models: "custom-image-model", BaseURL: &server.URL}
			stored.SetSetting(kitdto.ChannelSettings{TaskPluginKey: "async-image"})
			require.NoError(t, model.DB.Create(stored).Error)
			c, info := newTaskSubmitContext(t, "custom-image-model", "")
			c.Set("task_request", map[string]any{"prompt": "poster", "n": 2})
			c.Set("task_plugin_key", "async-image")
			c.Set("group", "default")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeTaskPlugin)
			common.SetContextKey(c, constant.ContextKeyChannelId, stored.Id)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			info.OriginModelName, info.UserGroup, info.UsingGroup = "custom-image-model", "default", "default"
			info.Billing = billing
			result, taskErr := RelayTaskSubmit(c, info)
			if tc.code != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.code, taskErr.Code)
				assert.Equal(t, tc.noRetry, taskErr.NoRetry)
				if tc.wallet == 0 {
					assert.Zero(t, posts)
				} else {
					assert.Equal(t, 1, posts)
				}
				return
			}
			require.Nil(t, taskErr, "%+v", taskErr)
			assert.Equal(t, 1, posts)
			assert.Equal(t, "upstream-original", result.UpstreamTaskID)
			assert.Equal(t, 100000, result.Quota)
			assert.Nil(t, result.Immediate)
		})
	}
}

func TestRelayTaskSubmitAsyncVideoBillingAndRetryBoundary(t *testing.T) {
	setupRelayChannelDB(t)
	saveBillingConfig(t)
	service.InitHttpClient()
	source, err := plugins.Source("async-compatible")
	require.NoError(t, err)
	registry := pluginruntime.NewRegistry()
	plugin, err := registry.RegisterFactory(source, pluginruntime.Options{Key: "async-compatible"})
	require.NoError(t, err)
	previousRegistry := pluginruntime.DefaultRegistry
	pluginruntime.DefaultRegistry = registry
	t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })
	const expression = `u("resolution") == "1080p" ? tier("high", u("seconds") * 0.4) : tier("other", u("seconds") * 0.1)`
	overrides, err := common.Marshal(map[string]string{
		"async-compatible::wan3.0": expression,
		"sora::wan3.0":             `tier("wrong-provider", u("seconds") * 99)`,
	})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		billing_setting.PluginBillingExprOption: string(overrides),
		"group_ratio_setting.group_ratio":       `{"default":1}`,
	}))
	image := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 24)...)
	for _, tc := range []struct {
		name, resolution, wantCode, reply  string
		wallet, uploadStatus, submitStatus int
		wantUploads, wantGenerations       int
		wantQuota                          int
		noRetry                            bool
	}{
		{name: "no funds prevents every upstream request", wallet: 0, wantCode: "insufficient_user_quota"},
		{name: "upload rejection precedes generation", wallet: 1 << 30, uploadStatus: 400, wantUploads: 1, wantCode: "video_reference_upload_failed"},
		{name: "successful task uses own plugin price", wallet: 1 << 30, uploadStatus: 201, submitStatus: 202, reply: `{"id":"video-task","status":"created"}`, wantUploads: 1, wantGenerations: 1, wantQuota: 300000},
		{name: "unknown output tier reserves highest price", resolution: "adaptive", wallet: 1 << 30, uploadStatus: 200, submitStatus: 202, reply: `{"id":"video-task","status":"created"}`, wantUploads: 1, wantGenerations: 1, wantQuota: 1200000},
		{name: "server failure cannot retry generation", wallet: 1 << 30, uploadStatus: 200, submitStatus: 502, reply: `{"error":"failed"}`, wantUploads: 1, wantGenerations: 1, wantCode: "fail_to_fetch_task", noRetry: true},
		{name: "rate limit cannot change channel after submit", wallet: 1 << 30, uploadStatus: 200, submitStatus: 429, reply: `{"error":"busy"}`, wantUploads: 1, wantGenerations: 1, wantCode: "fail_to_fetch_task", noRetry: true},
		{name: "missing task ID cannot retry generation", wallet: 1 << 30, uploadStatus: 200, submitStatus: 202, reply: `{}`, wantUploads: 1, wantGenerations: 1, wantCode: "plugin_submit_response_failed", noRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billing := &imageReservation{limit: tc.wallet}
			uploads, generations := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Greater(t, billing.held, 0)
				switch r.URL.Path {
				case "/v1/files":
					uploads++
					w.WriteHeader(tc.uploadStatus)
					_, _ = w.Write([]byte(`{"id":"file_abcdefghijklmnop"}`))
				case "/v1/generations":
					generations++
					assert.NotEmpty(t, r.Header.Get("Idempotency-Key"))
					w.WriteHeader(tc.submitStatus)
					_, _ = w.Write([]byte(tc.reply))
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			c, info := newTaskSubmitContext(t, "wan3.0", "")
			resolution := tc.resolution
			if resolution == "" {
				resolution = "720p"
			}
			c.Set("task_request", map[string]any{
				"prompt": "waves", "seconds": 6, "resolution": resolution,
				"images": []any{"data:" + "image/png;base64," + base64.StdEncoding.EncodeToString(image)},
			})
			c.Set("channel_type", constant.ChannelTypeTaskPlugin)
			c.Set("group", "default")
			c.Set("task_plugin_key", "async-compatible")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			info.OriginModelName, info.UserGroup, info.UsingGroup = "wan3.0", "default", "default"
			info.Billing = billing
			result, taskErr := RelayTaskSubmit(c, info)
			assert.Equal(t, tc.wantUploads, uploads)
			assert.Equal(t, tc.wantGenerations, generations)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Equal(t, tc.noRetry, taskErr.NoRetry)
				assert.Nil(t, result)
				return
			}
			require.Nil(t, taskErr, "%+v", taskErr)
			require.NotNil(t, result)
			assert.Equal(t, tc.wantQuota, result.Quota)
			snapshot := info.TieredBillingSnapshot
			require.NotNil(t, snapshot)
			assert.Equal(t, expression, snapshot.ExprString)
			assert.True(t, snapshot.VideoUsagePending)
			settled, facts, err := service.EvaluateTaskCompletionUsage(snapshot, map[string]any{"seconds": float64(5), "resolution": "1080p"})
			require.NoError(t, err)
			assert.Equal(t, 1000000, settled.ActualQuotaAfterGroup)
			assert.Equal(t, "1080p", facts["resolution"])
			_, _, err = service.EvaluateTaskCompletionUsage(snapshot, nil)
			assert.Error(t, err, "missing actual usage must retain the reservation")
		})
	}
}

func TestRelayTaskSubmitSDCompatibleBillingAndRetryBoundary(t *testing.T) {
	setupRelayChannelDB(t)
	saveBillingConfig(t)
	service.InitHttpClient()
	previousAddress := system_setting.TaskPublicAddress
	system_setting.TaskPublicAddress = "https://gateway.example"
	t.Cleanup(func() { system_setting.TaskPublicAddress = previousAddress })
	var referenceBytes bytes.Buffer
	require.NoError(t, png.Encode(&referenceBytes, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	localReference := "data:" + "image/png;base64," + base64.StdEncoding.EncodeToString(referenceBytes.Bytes())
	source, err := plugins.Source("sd-compatible")
	require.NoError(t, err)
	registry := pluginruntime.NewRegistry()
	plugin, err := registry.RegisterFactory(source, pluginruntime.Options{Key: "sd-compatible"})
	require.NoError(t, err)
	_, err = registry.Register(`
export const meta = {apiVersion:1,key:"native-sd-overlap",name:"Native shared provider",version:"1.0.0",author:{name:"Test"},models:["shared-sd-model"],fetchMode:"per_task",usageSchema:{credits:{type:"number",unit:"credit"}}};
export function buildSubmitRequest(){return {};}
export function parseSubmitResponse(){return {};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {};}
`, pluginruntime.Options{})
	require.NoError(t, err)
	_, err = registry.Register(`
export const meta = {apiVersion:1,key:"sd-egress-reject",name:"Reject prepared SD references",version:"1.0.0",author:{name:"Test"}};
export function egress(ctx, req) {
  if (!String(req.body.images[0]).startsWith("https://gateway.example/v1/video-references/")) throw new Error("expected a prepared local reference");
  return {action:"reject",code:"reference.blocked",message:"Reference rejected"};
}
`, pluginruntime.Options{})
	require.NoError(t, err)
	previousRegistry := pluginruntime.DefaultRegistry
	pluginruntime.DefaultRegistry = registry
	t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })
	require.NoError(t, model.DB.Create(&model.Channel{Type: constant.ChannelTypeTaskPlugin, Status: common.ChannelStatusEnabled, Models: "shared-sd-model",
		Setting: common.GetPointer(`{"task_plugin_key":"sd-compatible"}`)}).Error)
	model.InitChannelCache()
	const expression = `u("resolution") == "1080p" ? tier("high", u("seconds") * 0.4) : tier("other", u("seconds") * 0.1)`
	overrides, err := common.Marshal(map[string]string{
		"sd-compatible::sd2.0-mini-720p": expression,
		"sd-compatible::S-2.0-九图10s-线路一": expression,
		"sora::sd2.0-mini-720p":          `tier("wrong-provider", u("seconds") * 99)`,
	})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		billing_setting.PluginBillingExprOption: string(overrides),
		"group_ratio_setting.group_ratio":       `{"default":1}`,
		"billing_setting.billing_mode":          `{"shared-sd-model":"tiered_expr"}`,
		"billing_setting.billing_expr":          `{"shared-sd-model":"tier(\"native\", u(\"credits\") * 0.2)"}`,
	}))
	for _, tc := range []struct {
		name, reply, wantCode, model, mapping string
		wallet, status                        int
		noRetry, localImage, egressReject     bool
	}{
		{name: "reserve before generation using SD price", wallet: 1 << 30, status: 202, reply: `{"id":"sd-task","status":"queued"}`},
		{name: "shared model rejects incompatible provider price", model: "shared-sd-model", wallet: 1 << 30, wantCode: "model_price_error"},
		{name: "arbitrary model reaches upstream", model: "S-2.0-九图10s-线路一", wallet: 1 << 30, status: 202, reply: `{"id":"sd-task","status":"queued"}`},
		{name: "arbitrary mapped model reaches upstream", model: "S-2.0-九图10s-线路一", mapping: `{"S-2.0-九图10s-线路一":"vendor-sd-id"}`, wallet: 1 << 30, status: 202, reply: `{"id":"sd-task","status":"queued"}`},
		{name: "local image is stored after reservation", wallet: 1 << 30, status: 202, reply: `{"id":"sd-task","status":"queued"}`, localImage: true},
		{name: "no funds prevents storage and generation", wallet: 0, wantCode: "insufficient_user_quota", localImage: true},
		{name: "egress rejection removes prepared local references without generation", wallet: 1 << 30, wantCode: "request_rejected", localImage: true, egressReject: true},
		{name: "ambiguous submission cannot create another paid task", wallet: 1 << 30, status: 502, reply: `{}`, wantCode: "fail_to_fetch_task", noRetry: true},
		{name: "accepted reply without ID cannot retry generation", wallet: 1 << 30, status: 200, reply: `{}`, wantCode: "plugin_submit_response_failed", noRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("VIDEO_REFERENCE_DIR", dir)
			billing := &imageReservation{limit: tc.wallet}
			generations := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				generations++
				assert.Equal(t, 250000, billing.held)
				assert.Equal(t, "/v1/tasks/sora", r.URL.Path)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				var actual map[string]any
				require.NoError(t, common.DecodeJson(r.Body, &actual))
				assert.Equal(t, "5", actual["seconds"])
				wantModel := common.GetStringIfEmpty(tc.model, "sd2.0-mini-720p")
				if tc.mapping != "" {
					wantModel = "vendor-sd-id"
				}
				assert.Equal(t, wantModel, actual["model"])
				assert.Equal(t, "9:16", actual["ratio"])
				if tc.localImage {
					images := actual["images"].([]any)
					require.Len(t, images, 1)
					link, err := url.Parse(images[0].(string))
					require.NoError(t, err)
					assert.Equal(t, "gateway.example", link.Host)
					file, _, err := service.OpenVideoReference(path.Base(link.Path))
					require.NoError(t, err)
					file.Close()
				} else {
					assert.Equal(t, []any{"https://images.example/ref.png"}, actual["images"])
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.reply))
			}))
			defer server.Close()
			modelName := common.GetStringIfEmpty(tc.model, "sd2.0-mini-720p")
			c, info := newTaskSubmitContext(t, modelName, tc.mapping)
			reference := "https://images.example/ref.png"
			if tc.localImage {
				reference = localReference
			}
			c.Set("task_request", map[string]any{
				"prompt": "waves", "seconds": 5,
				"metadata": map[string]any{
					"aspect_ratio": "9:16", "resolution": "720p",
					"images": []any{reference},
				},
			})
			c.Set("channel_type", constant.ChannelTypeTaskPlugin)
			c.Set("group", "default")
			c.Set("task_plugin_key", "sd-compatible")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			info.OriginModelName, info.UserGroup, info.UsingGroup = modelName, "default", "default"
			info.Billing = billing
			if tc.egressReject {
				require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
					request_plugin_setting.InstancesOption: `[{"id":"sd-egress-reject","name":"Reject SD","plugin":"sd-egress-reject","enabled":true,"global":true}]`,
				}))
				t.Cleanup(func() {
					require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: "[]"}))
				})
				_, _, _, apiErr := requestplugin.SubmitIngress(c, kittypes.RelayFormatTask, info.OriginModelName)
				require.Nil(t, apiErr)
			}
			result, taskErr := RelayTaskSubmit(c, info)
			if tc.wallet == 0 || tc.egressReject || tc.wantCode == "model_price_error" {
				assert.Zero(t, generations)
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				assert.Empty(t, entries)
				if tc.egressReject {
					assert.Equal(t, 250000, billing.held, "rejection happens after preparation and reservation")
					require.Len(t, info.RequestPluginSteps, 1)
					assert.Equal(t, "reject", info.RequestPluginSteps[0].Action)
				}
			} else {
				assert.Equal(t, 1, generations)
			}
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				assert.Equal(t, tc.noRetry, taskErr.NoRetry)
				return
			}
			require.Nil(t, taskErr, "%+v", taskErr)
			require.NotNil(t, result)
			assert.Equal(t, 250000, result.Quota)
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.True(t, info.TieredBillingSnapshot.VideoUsagePending)
			assert.Equal(t, expression, info.TieredBillingSnapshot.ExprString)
			settled, _, err := service.EvaluateTaskCompletionUsage(info.TieredBillingSnapshot, map[string]any{"seconds": 6.5, "resolution": "1080p"})
			require.NoError(t, err)
			assert.Equal(t, 1300000, settled.ActualQuotaAfterGroup)
		})
	}
}

func TestRelayTaskSubmitCCompatibleBillingAndRetryBoundary(t *testing.T) {
	setupRelayChannelDB(t)
	saveBillingConfig(t)
	service.InitHttpClient()
	source, err := plugins.Source("c-compatible")
	require.NoError(t, err)
	registry := pluginruntime.NewRegistry()
	plugin, err := registry.RegisterFactory(source, pluginruntime.Options{Key: "c-compatible"})
	require.NoError(t, err)
	previousRegistry := pluginruntime.DefaultRegistry
	pluginruntime.DefaultRegistry = registry
	t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })
	const expression = `tier("video", u("seconds") * 0.1)`
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		billing_setting.PluginBillingExprOption: `{"c-compatible::client-video":"tier(\"video\", u(\"seconds\") * 0.1)","sora::client-video":"tier(\"wrong\", u(\"seconds\") * 99)"}`,
		"group_ratio_setting.group_ratio":       `{"default":1}`,
	}))
	var reference bytes.Buffer
	require.NoError(t, png.Encode(&reference, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	for _, tc := range []struct {
		name, reply, wantCode, wantMessage string
		wallet, status                     int
		wantRequests                       int
	}{
		{"mapped model and reserved upload", `{"id":"upstream-123","status":"queued","content_url":"https://private.example"}`, "", "", 1 << 30, 202, 2},
		{"no funds prevents upload and generation", "", "insufficient_user_quota", "", 0, 0, 0},
		{"reference upload rejected", "", "video_reference_upload_failed", "reference image upload failed (HTTP 503)", 1 << 30, 503, 1},
		{"reference upload disconnected", "", "video_reference_upload_failed", "reference image upload failed", 1 << 30, -1, 1},
		{"reference upload rejected after channel fallback", "", "video_reference_upload_failed", "reference image upload failed (HTTP 503)", 1 << 30, 503, 1},
		{"ambiguous submission is not retried", `{"error":"private-provider https://private.example"}`, "fail_to_fetch_task", "Video submission failed (HTTP 502)", 1 << 30, 502, 2},
		{"validation field and reason survive without echoed input", `{"detail":[{"loc":["body","resolution"],"type":"value_error","msg":"private-provider rejected sk-secret https://private.example","input":"data:image/png;base64,cHJpdmF0ZQ==","ctx":{"error":"private-provider"}}]}`, "fail_to_fetch_task", "Video submission failed (HTTP 422): resolution: invalid value (value_error)", 1 << 30, 422, 2},
		{"missing field is actionable", `{"detail":[{"loc":["body","frame_rate"],"type":"missing","msg":"Field required"}]}`, "fail_to_fetch_task", "Video submission failed (HTTP 422): frame_rate: required field (missing)", 1 << 30, 422, 2},
		{"multiple validation fields are bounded", `{"detail":[{"loc":["body","resolution"],"type":"literal_error"},{"loc":["body","frame_rate"],"type":"int_parsing"},{"loc":["body","prompt"],"type":"string_too_long"},{"loc":["body","model"],"type":"missing"}]}`, "fail_to_fetch_task", "Video submission failed (HTTP 422): resolution: unsupported value (literal_error); frame_rate: expected integer (int_parsing); prompt: value too long (string_too_long)", 1 << 30, 422, 2},
		{"structured error preserves safe code", `{"error":{"param":"resolution","code":"unsupported_value","message":"private-provider supports only secret-model https://private.example"}}`, "fail_to_fetch_task", "Video submission failed (HTTP 400): resolution: unsupported value (unsupported_value)", 1 << 30, 400, 2},
		{"structured error type supplies safe reason", `{"error":{"param":"size","type":"invalid_request_error","message":"private-provider"}}`, "fail_to_fetch_task", "Video submission failed (HTTP 400): size: invalid request (invalid_request_error)", 1 << 30, 400, 2},
		{"unknown field never exposes provider identity", `{"error":{"param":"private-provider","code":"invalid_value","message":"sk-secret"}}`, "fail_to_fetch_task", "Video submission failed (HTTP 400): invalid value (invalid_value)", 1 << 30, 400, 2},
		{"unknown code and arbitrary message remain private", `{"error":{"param":"resolution","code":"private-provider","message":"sk-secret"}}`, "fail_to_fetch_task", "Video submission failed (HTTP 400)", 1 << 30, 400, 2},
		{"validation with unknown type remains private", `{"detail":[{"loc":["body","resolution"],"type":"private-provider","msg":"sk-secret"}]}`, "fail_to_fetch_task", "Video submission failed (HTTP 422)", 1 << 30, 422, 2},
		{"HTML remains private", `<html>private-provider https://private.example sk-secret</html>`, "fail_to_fetch_task", "Video submission failed (HTTP 502)", 1 << 30, 502, 2},
		{"trailing JSON is rejected", `{"error":{"param":"resolution","code":"invalid_value"}} {"message":"private-provider"}`, "fail_to_fetch_task", "Video submission failed (HTTP 400)", 1 << 30, 400, 2},
		{"oversized body is rejected", `{"error":{"param":"resolution","code":"invalid_value"},"input":"` + strings.Repeat("x", 64<<10) + `"}`, "fail_to_fetch_task", "Video submission failed (HTTP 400)", 1 << 30, 400, 2},
		{"unconfirmed transport is logged without its private cause", "", "do_request_failed", "Video submission could not be confirmed", 1 << 30, -1, 2},
		{"missing task ID is not retried", `{}`, "plugin_submit_response_failed", "", 1 << 30, 202, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			billing := &imageReservation{limit: tc.wallet}
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				assert.Equal(t, 300000, billing.held)
				if r.URL.Path == "/v1/media/uploads" {
					require.NoError(t, r.ParseMultipartForm(1<<20))
					assert.Empty(t, r.MultipartForm.Value)
					if tc.wantCode == "video_reference_upload_failed" {
						if tc.status == -1 {
							conn, _, err := w.(http.Hijacker).Hijack()
							require.NoError(t, err)
							require.NoError(t, conn.Close())
						} else {
							w.WriteHeader(tc.status)
						}
						return
					}
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"media_id":"med_reference"}`))
					return
				}
				assert.Equal(t, "/v1/videos", r.URL.Path)
				var actual map[string]any
				require.NoError(t, common.DecodeJson(r.Body, &actual))
				assert.Equal(t, float64(6), actual["seconds"])
				assert.Equal(t, "mapped-video", actual["model"])
				assert.Equal(t, "768p", actual["resolution"])
				assert.NotContains(t, actual, "duration")
				assert.NotContains(t, actual, "metadata")
				assert.NotEmpty(t, r.Header.Get("Idempotency-Key"))
				if tc.status == -1 {
					conn, _, err := w.(http.Hijacker).Hijack()
					require.NoError(t, err)
					_, err = conn.Write([]byte("HTTP/1.1 invalid\r\n\r\n"))
					require.NoError(t, err)
					require.NoError(t, conn.Close())
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.reply))
			}))
			defer server.Close()
			c, info := newTaskSubmitContext(t, "client-video", `{"client-video":"mapped-video"}`)
			c.Set("task_request", map[string]any{
				"prompt": "waves", "seconds": 6, "metadata": map[string]any{
					"duration": 10, "resolution": "768p", "images": []any{"data:" + "image/png;base64," + base64.StdEncoding.EncodeToString(reference.Bytes())},
				},
			})
			c.Set("channel_type", constant.ChannelTypeTaskPlugin)
			c.Set("group", "default")
			c.Set("task_plugin_key", "c-compatible")
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Generation: registry.Generation(), Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			info.OriginModelName, info.UserGroup, info.UsingGroup = "client-video", "default", "default"
			info.Billing = billing
			service.AppendUsedChannel(c, 1)
			if tc.name == "reference upload rejected after channel fallback" {
				service.AppendUsedChannel(c, 2)
			}
			result, taskErr := RelayTaskSubmit(c, info)
			assert.Equal(t, tc.wantRequests, requests)
			if tc.wantCode != "" {
				require.NotNil(t, taskErr)
				assert.Equal(t, tc.wantCode, taskErr.Code)
				if tc.wantCode == "video_reference_upload_failed" {
					assert.Equal(t, http.StatusBadGateway, taskErr.StatusCode)
					assert.Equal(t, tc.wantMessage, taskErr.Message)
					details := dto.TaskSubmitFailure{Stage: "reference_upload", Reason: "transport"}
					if tc.name != "reference upload rejected after channel fallback" {
						details.GenerationSubmitted = common.GetPointer(false)
					}
					if tc.status > 0 {
						details.Reason, details.UpstreamStatus = "upstream_http", tc.status
					}
					assert.Equal(t, details, taskErr.Data)
					return
				}
				assert.Equal(t, tc.wallet > 0, taskErr.NoRetry)
				if taskErr.NoRetry {
					details := dto.TaskSubmitFailure{Stage: "generation_submit", Reason: "unconfirmed"}
					if tc.status >= 300 {
						details.Reason, details.UpstreamStatus = "upstream_http", tc.status
					}
					assert.Equal(t, details, taskErr.Data)
				}
				assert.NotContains(t, taskErr.Message, "private-provider")
				assert.NotContains(t, taskErr.Message, "private.example")
				if tc.wantMessage != "" {
					assert.Equal(t, tc.wantMessage, taskErr.Message)
					require.NotNil(t, taskErr.Error)
					assert.Equal(t, tc.wantMessage, taskErr.Error.Error())
					assert.False(t, taskErr.LocalError, "upstream failures must use normal correlated error logging")
					if tc.status != -1 {
						assert.Equal(t, tc.status, taskErr.StatusCode)
					} else {
						assert.Equal(t, http.StatusBadGateway, taskErr.StatusCode)
					}
				}
				return
			}
			require.Nil(t, taskErr, "%+v", taskErr)
			require.NotNil(t, result)
			assert.Equal(t, "upstream-123", result.UpstreamTaskID)
			assert.Equal(t, 300000, result.Quota)
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, expression, info.TieredBillingSnapshot.ExprString)
			settled, _, err := service.EvaluateTaskCompletionUsage(info.TieredBillingSnapshot, map[string]any{"seconds": 6.5})
			require.NoError(t, err)
			assert.Equal(t, 325000, settled.ActualQuotaAfterGroup)
		})
	}
}

func TestRelayTaskSubmitVideoBillingLegacyFallback(t *testing.T) {
	database := setupRelayChannelDB(t)
	saveBillingConfig(t)
	service.InitHttpClient()
	const source = `
export const meta = {apiVersion:1,key:"sora",name:"Video",version:"1.0.0",author:{name:"Test"},models:["factory-video"],fetchMode:"per_task",usageSchema:{seconds:{type:"number",unit:"second"},resolution:{enum:["480p","720p","1080p"]}}};
export function buildSubmitRequest(ctx) { return {url:ctx.baseUrl+"/submit",method:"POST",body:{model:ctx.upstreamModel},action:"text_to_video"}; }
export function parseSubmitResponse(ctx,response) { return {taskId:response.body.id}; }
export function buildQueryRequest(ctx) { return {url:ctx.baseUrl+"/query"}; }
export function parseTaskResult() { return {status:"SUCCESS"}; }
export function extractUsage(ctx) { return Object.assign({seconds:6}, ctx.requestBody.resolution ? {resolution:ctx.requestBody.resolution} : {}); }
`
	registry := pluginruntime.NewRegistry()
	_, err := registry.Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	native := strings.ReplaceAll(source, `key:"sora"`, `key:"native-video"`)
	native = strings.ReplaceAll(native, `"factory-video"`, `"shared-video"`)
	_, err = registry.Register(native, pluginruntime.Options{})
	require.NoError(t, err)
	previousRegistry := pluginruntime.DefaultRegistry
	pluginruntime.DefaultRegistry = registry
	t.Cleanup(func() { pluginruntime.DefaultRegistry = previousRegistry })

	common.OptionMapRWMutex.Lock()
	previousOptions := common.OptionMap
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	previousBindings, hadBindings := common.OptionMap[billing_setting.VideoBillingOption]
	common.OptionMap[billing_setting.VideoBillingOption] = `{"channel_ids":[84302],"models":[]}`
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		if hadBindings {
			common.OptionMap[billing_setting.VideoBillingOption] = previousBindings
		} else {
			delete(common.OptionMap, billing_setting.VideoBillingOption)
		}
		common.OptionMap = previousOptions
		common.OptionMapRWMutex.Unlock()
	})
	require.NoError(t, database.Create(&model.Channel{
		Id: 84302, Name: "compatible video", Type: constant.ChannelTypeOpenAI,
		Models: "custom-video,shared-video",
	}).Error)
	const expression = `tier("720p", u("seconds") * 0.075)`
	for _, tc := range []struct {
		name, model string
		override    bool
		wantError   bool
		auto        bool
		expression  string
		wantQuota   int
	}{
		{name: "unknown alias uses sora price", model: "custom-video", override: true},
		{name: "native collision rejects inherited price", model: "shared-video", wantError: true},
		{name: "native collision accepts explicit sora price", model: "shared-video", override: true},
		{name: "auto reserves most expensive resolution", model: "custom-video", override: true, auto: true,
			expression: `u("resolution") == "480p" ? tier("480p", u("seconds") * 0.26) : u("resolution") == "720p" ? tier("720p", u("seconds") * 0.19) : tier("1080p", u("seconds") * 0.12)`,
			wantQuota:  780000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selectedExpression := expression
			if tc.expression != "" {
				selectedExpression = tc.expression
			}
			prices := map[string]string{}
			if tc.override {
				prices["sora::"+tc.model] = selectedExpression
			}
			encoded, err := common.Marshal(prices)
			require.NoError(t, err)
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
				billing_setting.PluginBillingExprOption: string(encoded),
				"billing_setting.billing_mode":          `{"shared-video":"tiered_expr"}`,
				"billing_setting.billing_expr":          `{"shared-video":"tier(\"native\", 9)"}`,
				"group_ratio_setting.group_ratio":       `{"default":1}`,
			}))
			requests := make(chan struct{}, 1)
			billing := &imageReservation{limit: 1 << 30}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests <- struct{}{}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"video-42"}`))
			}))
			defer server.Close()
			c, info := newTaskSubmitContext(t, tc.model, "")
			if !tc.auto {
				c.Set("task_request", map[string]any{"prompt": "p", "resolution": "720p"})
			}
			c.Set("channel_type", constant.ChannelTypeOpenAI)
			c.Set("group", "default")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			info.OriginModelName, info.UserGroup, info.UsingGroup = tc.model, "default", "default"
			info.Billing = billing

			result, taskErr := RelayTaskSubmit(c, info)
			pinned := c.MustGet(pluginruntime.ContextKeyPinnedPlugin).(pluginruntime.PinnedPlugin)
			require.NotNil(t, pinned.Plugin)
			assert.Equal(t, "sora", pinned.Plugin.Meta.Key)
			if tc.wantError {
				require.NotNil(t, taskErr)
				assert.Equal(t, "model_price_error", taskErr.Code)
				assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
				assert.Nil(t, result)
				assert.Empty(t, requests, "invalid pricing must never reach the upstream")
				assert.Zero(t, billing.held, "invalid pricing must never reserve funds")
				return
			}
			require.Nil(t, taskErr, "submission error: %+v", taskErr)
			require.NotNil(t, result)
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, selectedExpression, info.TieredBillingSnapshot.ExprString)
			wantQuota := 225000
			if tc.wantQuota != 0 {
				wantQuota = tc.wantQuota
			}
			assert.Equal(t, wantQuota, result.Quota)
			assert.Equal(t, result.Quota, billing.held)
			assert.Len(t, requests, 1)
			if tc.auto {
				assert.NotContains(t, info.TieredBillingSnapshot.UsageFacts, "resolution", "a reservation must not invent the actual resolution")
				settled, facts, err := service.EvaluateTaskCompletionUsage(info.TieredBillingSnapshot, map[string]any{"seconds": float64(5), "resolution": "720p"})
				require.NoError(t, err)
				assert.Equal(t, 475000, settled.ActualQuotaAfterGroup)
				assert.Equal(t, "720p", facts["resolution"])
				_, _, err = service.EvaluateTaskCompletionUsage(info.TieredBillingSnapshot, map[string]any{"seconds": float64(5)})
				assert.Error(t, err, "unknown output resolution cannot select the expression fallback tier")
			}
		})
	}
}
