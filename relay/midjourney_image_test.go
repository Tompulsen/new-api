package relay

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func midjourneyContext(t *testing.T, body, contentType string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	path := "/v1/images/generations"
	if strings.HasPrefix(contentType, "multipart/") {
		path = "/v1/images/edits"
	}
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", contentType)
	common.SetContextKey(c, constant.ContextKeyUserId, 43)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyChannelId, 8)
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, service.MidjourneyImageModel)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: true})
	return c, recorder
}

func midjourneyInfo(t *testing.T, c *gin.Context) *relaycommon.RelayInfo {
	t.Helper()
	mode := relayconstant.Path2RelayMode(c.Request.URL.Path)
	request, err := helper.GetAndValidOpenAIImageRequest(c, mode)
	require.NoError(t, err)
	info := &relaycommon.RelayInfo{
		OriginModelName: service.MidjourneyImageModel, UserId: 43, Request: request,
		RequestURLPath: c.Request.URL.Path, RelayMode: mode, RelayFormat: types.RelayFormatOpenAIImage,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 8, ChannelType: constant.ChannelTypeOpenAI},
	}
	input, err := helper.ResolveIncomingBillingExprRequestInput(c, info, true)
	require.NoError(t, err)
	require.NotContains(t, string(input.Body), "prompt")
	require.NotContains(t, string(input.Body), "task_id")
	info.BillingRequestInput = &input
	return info
}

// Different fixture prices expose a wrong tier even when production uses a flat fee.
const midjourneyTiers = `(param("button") == "upsample1" || param("button") == "upsample2" || param("button") == "upsample3" || param("button") == "upsample4") ? tier("pick", fixed(1)) : (param("button") == "upscale_subtle" || param("button") == "upscale_creative") ? (param("mode") == "turbo" ? tier("hd_turbo", fixed(7)) : param("mode") == "fast" ? tier("hd_fast", fixed(6)) : tier("hd_relax", fixed(5))) : (param("mode") == "turbo" ? tier("turbo", fixed(4)) : param("mode") == "fast" ? tier("fast", fixed(3)) : tier("relax", fixed(2)))`

func TestMidjourneyImageTaskChainAndBilling(t *testing.T) {
	db := setupRelayChannelDB(t)
	require.NoError(t, db.AutoMigrate(&model.Ability{}))
	channel := &model.Channel{Id: 8, Type: constant.ChannelTypeOpenAI, Name: "fixture", Group: "default,vip", Models: "Midjourney", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: 8, Model: "Midjourney", Group: "default", Enabled: true}).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: 8, Model: "Midjourney", Group: "vip", Enabled: true}).Error)
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
	t.Cleanup(func() {
		require.NoError(t, db.Delete(channel).Error)
		require.NoError(t, db.Where("channel_id = ?", 8).Delete(&model.Ability{}).Error)
		model.InitChannelCache()
	})
	c, rec := midjourneyContext(t, `{"model":"Midjourney","prompt":"cup --v 7","mode":"fast","stylize":0,"raw":false}`, "application/json")
	info := midjourneyInfo(t, c)
	info.PriceData.UsePrice = true
	c.Set(common.CommunityWalletUserKey, 43)
	response := `{"task_id":"provider-id","mode":"turbo","buttons":["upsample2","variation3","unknown"],"data":[{"url":"https://images.example/grid"},{"url":"https://images.example/1"},{"url":"https://images.example/2"},{"url":"https://images.example/3"},{"url":"https://images.example/4"}]}`
	_, apiErr := openai.OpenaiImageHandler(c, info, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))})
	require.Nil(t, apiErr)
	require.Equal(t, 1.0, info.PriceData.OtherRatios()["n"])
	require.NotContains(t, rec.Body.String(), "provider-id")
	var result struct {
		TaskID  string   `json:"task_id"`
		Buttons []string `json:"buttons"`
		Mode    string   `json:"mode"`
		Data    []any    `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
	require.Len(t, result.Data, 5)
	require.Equal(t, "fast", result.Mode)
	require.Equal(t, []string{"upsample2", "variation3"}, result.Buttons)
	require.True(t, strings.HasPrefix(result.TaskID, "mj1_"))
	token := result.TaskID
	info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{
		ExprString: `tier("request", fixed(4.2))`, ExprHash: billingexpr.ExprHashString(`tier("request", fixed(4.2))`),
		BillingMode: "tiered_expr", GroupRatio: 1, QuotaPerUnit: common.QuotaPerUnit,
	}
	ok, quota, settled := service.TryTieredSettle(info, billingexpr.TokenParams{})
	require.True(t, ok)
	require.NotNil(t, settled)
	require.Equal(t, common.QuotaRound(4.2*common.QuotaPerUnit), quota)
	for _, tc := range []struct{ button, tier string }{{"variation3", "fast"}, {"upsample2", "pick"}} {
		body := fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":%q}`, token, tc.button)
		c, rec = midjourneyContext(t, body, "application/json")
		require.NoError(t, service.PinMidjourneyImageTask(c))
		pin, found, _ := service.GetChannelConstraints(c).ResolvedPin()
		require.True(t, found)
		require.Equal(t, 8, pin.ChannelId)
		info = midjourneyInfo(t, c)
		_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
		require.NoError(t, err)
		require.Equal(t, tc.tier, trace.MatchedTier)
		require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "provider-id", "button": tc.button}, helper.MidjourneyImage(c).JSON)
	}
	response = `{"task_id":"next-id","buttons":["upscale_subtle"],"data":[{"url":"https://images.example/single"}]}`
	_, apiErr = openai.OpenaiImageHandler(c, info, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))})
	require.Nil(t, apiErr)
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
	require.NotEqual(t, token, result.TaskID)
	c, _ = midjourneyContext(t, fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"upscale_subtle"}`, result.TaskID), "application/json")
	info = midjourneyInfo(t, c)
	_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
	require.NoError(t, err)
	require.Equal(t, "hd_fast", trace.MatchedTier)
	for _, tc := range []struct {
		token, button, extra string
		user, channel        int
	}{
		{token, "reroll", "", 43, 8}, {token, "upsample2", `,"mode":"relax"`, 43, 8},
		{token + "A", "upsample2", "", 43, 8}, {token, "upsample2", "", 44, 8}, {token, "upsample2", "", 43, 9},
	} {
		body := fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":%q%s}`, tc.token, tc.button, tc.extra)
		c, _ := midjourneyContext(t, body, "application/json")
		common.SetContextKey(c, constant.ContextKeyUserId, tc.user)
		common.SetContextKey(c, constant.ContextKeyChannelId, tc.channel)
		_, err = helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err)
	}
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "vip")
	require.Error(t, service.PinMidjourneyImageTask(c))
	_, err = helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
	require.Error(t, err, "the same channel must not authorize a different price group")

	t.Run("auto keeps the actual group", func(t *testing.T) {
		oldGroups, oldRatios := setting.UserUsableGroups2JSONString(), ratio_setting.GroupRatio2JSONString()
		oldAuto := setting.AutoGroups2JsonString()
		t.Cleanup(func() {
			require.NoError(t, setting.UpdateAutoGroupsByJsonString(oldAuto))
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(oldGroups))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldRatios))
		})
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2}`))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["default","vip"]`))
		c, rec := midjourneyContext(t, `{"model":"Midjourney","prompt":"cup"}`, "application/json")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "auto")
		common.SetContextKey(c, constant.ContextKeyAutoGroup, "vip")
		info := midjourneyInfo(t, c)
		_, apiErr := openai.OpenaiImageHandler(c, info, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))})
		require.Nil(t, apiErr)
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &result))
		c, _ = midjourneyContext(t, fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"upscale_subtle"}`, result.TaskID), "application/json")
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "auto")
		require.NoError(t, service.PinMidjourneyImageTask(c))
		require.Equal(t, "vip", common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
		midjourneyInfo(t, c)
		common.SetContextKey(c, constant.ContextKeyAutoGroup, "default")
		_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err)
		common.SetContextKey(c, constant.ContextKeyAutoGroup, "vip")
		common.SetContextKey(c, constant.ContextKeyTokenAutoGroups, []string{"default"})
		require.Error(t, service.PinMidjourneyImageTask(c))
		_, err = helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err)
	})
}

func TestMidjourneyIndexedGrid(t *testing.T) {
	// Shape of the V7 Relax response: one grid and opaque control identifiers.
	const grid = `{"buttons":["amx1_0","amx1_1","amx1_2","amx1_3","amx1_4","amx1_5","amx1_6","amx1_7","amx1_8"],"created":1797274281,"data":[{"url":"https://images.example/mj-media/r/grid"}],"task_id":"private-grid"}`
	type result struct {
		ID      string   `json:"task_id"`
		Buttons []string `json:"buttons"`
		Data    []any    `json:"data"`
	}
	relayAs := func(input, response string, walletUser int) result {
		t.Helper()
		c, rec := midjourneyContext(t, input, "application/json")
		c.Set(common.CommunityWalletUserKey, walletUser)
		info := midjourneyInfo(t, c)
		_, apiErr := openai.OpenaiImageHandler(c, info, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(response))})
		require.Nil(t, apiErr)
		require.NotContains(t, rec.Body.String(), "amx1_")
		require.NotContains(t, rec.Body.String(), "private-grid")
		var out result
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	relayResult := func(input, response string) result { return relayAs(input, response, 0) }
	t.Run("V9 delivers images without follow-up credentials", func(t *testing.T) {
		for _, out := range []result{
			relayAs(`{"model":"Midjourney","prompt":"cat","version":"9"}`, grid, 43),
			relayResult(`{"model":"Midjourney","prompt":"cat --v 9"}`, `{"task_id":"private-grid","buttons":["upsample1","reroll"],"data":[{"url":"https://images.example/grid"}]}`),
			relayAs(`{"model":"Midjourney","prompt":"cat --version=9"}`, `{"data":[{"url":"https://images.example/grid"}]}`, 43),
		} {
			assert.Len(t, out.Data, 1)
			assert.Empty(t, out.ID)
			assert.Empty(t, out.Buttons)
		}
	})
	const input = `{"model":"Midjourney","prompt":"cat","mode":"relax","version":"7","n":1}`
	parent := relayResult(input, grid)
	require.Equal(t, []string{"upsample1", "upsample2", "upsample3", "upsample4", "reroll", "variation1", "variation2", "variation3", "variation4"}, parent.Buttons)
	buttonRequest := func(id, button string) string {
		return fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":%q}`, id, button)
	}
	for i, button := range parent.Buttons {
		c, _ := midjourneyContext(t, buttonRequest(parent.ID, button), "application/json")
		info := midjourneyInfo(t, c)
		require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "private-grid", "button": fmt.Sprintf("amx1_%d", i)}, helper.MidjourneyImage(c).JSON)
		require.Equal(t, button, helper.MidjourneyImage(c).Button)
		_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
		require.NoError(t, err)
		tier := "relax"
		if i < 4 {
			tier = "pick"
		}
		require.Equal(t, tier, trace.MatchedTier)
	}
	for _, denied := range []string{"amx1_0", "amx1_4", "low_variation", "pan_left", "zoom_out_2", "upscale_subtle", "variation5"} {
		c, _ := midjourneyContext(t, buttonRequest(parent.ID, denied), "application/json")
		_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err)
	}
	pick := buttonRequest(parent.ID, "upsample1")
	const shortPick = `{"task_id":"private-pick","buttons":["amx1_0","amx1_1","amx1_2","amx1_3","amx1_4","amx1_5","amx1_6","amx1_7","amx1_8","amx1_9"],"data":[{"url":"https://images.example/single"}]}`
	picked := strings.Replace(shortPick, `"amx1_9"`, `"amx1_9","amx1_10","amx1_11","amx1_12","amx1_13","amx1_14"`, 1)
	communityButtons := []string{"upscale_subtle", "low_variation", "high_variation", "zoom_out_2", "zoom_out_1_5", "pan_left", "pan_right", "pan_up", "pan_down"}
	t.Run("single pick variations pan and zoom keep their original slots and return a new grid", func(t *testing.T) {
		child := relayAs(pick, picked, 43)
		require.Equal(t, communityButtons, child.Buttons)
		for _, item := range []struct{ button, wire string }{
			{"low_variation", "amx1_2"}, {"high_variation", "amx1_3"},
			{"zoom_out_2", "amx1_5"}, {"zoom_out_1_5", "amx1_6"},
			{"pan_left", "amx1_8"}, {"pan_right", "amx1_9"}, {"pan_up", "amx1_10"}, {"pan_down", "amx1_11"},
		} {
			action := buttonRequest(child.ID, item.button)
			c, _ := midjourneyContext(t, action, "application/json")
			_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
			require.Error(t, err, "direct calls cannot inherit community actions from a V7 pick")
			c, _ = midjourneyContext(t, action, "application/json")
			c.Set(common.CommunityWalletUserKey, 43)
			info := midjourneyInfo(t, c)
			require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "private-pick", "button": item.wire}, helper.MidjourneyImage(c).JSON)
			require.Equal(t, item.button, helper.MidjourneyImage(c).Button)
			_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
			require.NoError(t, err)
			require.Equal(t, "relax", trace.MatchedTier)
			next := relayAs(action, strings.Replace(grid, "private-grid", "extended-grid", 1), 43)
			require.Equal(t, parent.Buttons, next.Buttons)
			c, _ = midjourneyContext(t, buttonRequest(next.ID, "upsample2"), "application/json")
			c.Set(common.CommunityWalletUserKey, 43)
			midjourneyInfo(t, c)
			require.Equal(t, "extended-grid", helper.MidjourneyImage(c).JSON["task_id"])
		}
	})
	t.Run("U2 only offers actions accepted by the original 15-button pick", func(t *testing.T) {
		for _, tc := range []struct{ name, generation, tier string }{
			{"auto", `{"model":"Midjourney","prompt":"cat","mode":"relax"}`, "hd_relax"},
			{"V7", `{"model":"Midjourney","prompt":"cat","version":"7","mode":"fast"}`, "hd_fast"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gridTask := relayAs(tc.generation, grid, 43)
				child := relayAs(buttonRequest(gridTask.ID, "upsample2"), picked, 43)
				require.Equal(t, communityButtons, child.Buttons)
				hd := buttonRequest(child.ID, "upscale_subtle")
				c, _ := midjourneyContext(t, hd, "application/json")
				c.Set(common.CommunityWalletUserKey, 43)
				info := midjourneyInfo(t, c)
				assert.Equal(t, map[string]any{"model": "Midjourney", "task_id": "private-pick", "button": "amx1_0"}, helper.MidjourneyImage(c).JSON)
				_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
				require.NoError(t, err)
				assert.Equal(t, tc.tier, trace.MatchedTier)
				assert.Empty(t, relayAs(hd, strings.Replace(picked, "private-pick", "private-hd", 1), 43).Buttons)
				for _, action := range []string{"upscale_creative", "reroll", "amx1_0", "amx1_1", "amx1_9", "amx1_14"} {
					c, _ = midjourneyContext(t, buttonRequest(child.ID, action), "application/json")
					c.Set(common.CommunityWalletUserKey, 43)
					_, err = helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
					assert.Error(t, err, "must reject %s before submission", action)
				}
				if tc.name == "auto" {
					direct, _ := midjourneyContext(t, hd, "application/json")
					_, err = helper.GetAndValidOpenAIImageRequest(direct, relayconstant.RelayModeImagesGenerations)
					assert.Error(t, err, "direct requests must not inherit community-only actions")
				}
			})
		}
	})
	t.Run("admin summary distinguishes an extended single pick without logging private values", func(t *testing.T) {
		c, rec := midjourneyContext(t, pick, "application/json")
		c.Set(common.CommunityWalletUserKey, 43)
		info := midjourneyInfo(t, c)
		info.ImageTiming = &relaycommon.ImageRelayTiming{}
		_, err := openai.OpenaiImageHandler(c, info, &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(picked))})
		require.Nil(t, err)
		summary, marshalErr := common.Marshal(info.ImageTiming.Midjourney)
		require.NoError(t, marshalErr)
		assert.JSONEq(t, fmt.Sprintf(`{"action":"upsample1","images":1,"returned":15,"available":%d,"decision":"indexed_pick_actions"}`, len(communityButtons)), string(summary))
		assert.NotContains(t, rec.Body.String(), "indexed_pick_actions")
	})
	for _, tc := range []struct{ generation, button, tier string }{
		{input, "upsample1", "hd_relax"},
		{`{"model":"Midjourney","prompt":"cat","version":"7","mode":"fast"}`, "upsample2", "hd_fast"},
		{`{"model":"Midjourney","prompt":"cat --version=7"}`, "upsample3", "hd_relax"},
		{`{"model":"Midjourney","prompt":"cat --v 7","mode":"turbo"}`, "upsample4", "hd_turbo"},
	} {
		gridTask := relayResult(tc.generation, grid)
		child := relayResult(buttonRequest(gridTask.ID, tc.button), picked)
		require.Equal(t, []string{"upscale_subtle"}, child.Buttons)
		hd := buttonRequest(child.ID, "upscale_subtle")
		c, _ := midjourneyContext(t, hd, "application/json")
		info := midjourneyInfo(t, c)
		require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "private-pick", "button": "amx1_0"}, helper.MidjourneyImage(c).JSON)
		_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
		require.NoError(t, err)
		require.Equal(t, tc.tier, trace.MatchedTier)
		require.Empty(t, relayResult(hd, strings.Replace(picked, "private-pick", "private-hd", 1)).Buttons)
		for _, denied := range []string{"amx1_0", "upscale_creative", "upsample1", "low_variation", "pan_right", "zoom_out_1_5", "reroll"} {
			c, _ := midjourneyContext(t, buttonRequest(child.ID, denied), "application/json")
			_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
			require.Error(t, err)
		}
	}
	for _, other := range []string{`"version":"8.2"`, `"niji_version":"7"`, `"size":"auto"`} {
		otherGrid := relayResult(strings.Replace(input, `"version":"7"`, other, 1), grid)
		require.Empty(t, relayResult(buttonRequest(otherGrid.ID, "upsample2"), picked).Buttons)
	}
	t.Run("community only offers confirmed or named actions on a single pick", func(t *testing.T) {
		const single = `{"task_id":"private-pick","buttons":[],"data":[{"url":"https://images.example/single"}]}`
		for _, response := range []string{
			strings.Replace(picked, `"data":`, `"image_urls":["https://images.example/single"],"data":`, 1),
			strings.Replace(picked, `"data":[{"url":"https://images.example/single"}]`, `"image_urls":["https://images.example/single"]`, 1),
		} {
			child := relayAs(pick, response, 43)
			require.Equal(t, communityButtons, child.Buttons)
		}
		for _, response := range []string{single, shortPick, strings.Replace(single, `[]`, `["amx1_5"]`, 1),
			strings.Replace(picked, `"amx1_13","amx1_14"`, `"amx1_14","amx1_13"`, 1)} {
			require.Empty(t, relayAs(pick, response, 43).Buttons)
		}
		mixed := strings.Replace(single, `[]`, `["pan_left","upscale_subtle"]`, 1)
		require.Equal(t, []string{"pan_left", "upscale_subtle"}, relayAs(pick, mixed, 43).Buttons)
		require.Empty(t, relayAs(pick, single, 44).Buttons)
		require.Empty(t, relayResult(pick, single).Buttons)
		legacy := relayResult(pick, single)
		c, _ := midjourneyContext(t, buttonRequest(legacy.ID, "upscale_subtle"), "application/json")
		c.Set(common.CommunityWalletUserKey, 43)
		_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err, "old tasks must not acquire new paid actions")
		oldPick := service.MidjourneyImageTask{ID: "old-pick", UserID: 43, ChannelID: 8, Group: "default", Mode: "fast",
			V7: true, LegacyIndexedUpscale: true, Buttons: []string{"upscale_subtle"}}
		oldToken, err := oldPick.Seal()
		require.NoError(t, err)
		c, _ = midjourneyContext(t, buttonRequest(oldToken, "upscale_subtle"), "application/json")
		c.Set(common.CommunityWalletUserKey, 43)
		_, err = helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err, "a legacy ten-slot token cannot authorize the new mapping")
		require.Empty(t, relayAs(buttonRequest(parent.ID, "variation1"), single, 43).Buttons)
		for _, invalid := range []string{
			strings.Replace(single, "private-pick", "private-grid", 1),
			strings.Replace(single, `"private-pick"`, `""`, 1),
			strings.Replace(grid, "private-grid", "another-grid", 1),
			strings.Replace(picked, `"data":`, `"image_urls":["https://images.example/other"],"data":`, 1),
			strings.Replace(single, `"data":`, `"image_urls":["https://images.example/1"],"data":`, 1),
			strings.Replace(picked, `"data":[`, `"data":[{"url":"https://images.example/2"},`, 1),
		} {
			require.Empty(t, relayAs(pick, invalid, 43).Buttons)
			require.Empty(t, relayResult(pick, invalid).Buttons)
		}
	})
	require.Empty(t, relayResult(input, picked).Buttons)
	require.Empty(t, relayResult(buttonRequest(parent.ID, "variation2"), picked).Buttons)
	require.Empty(t, relayResult(pick, strings.Replace(picked, "amx1_9", "amx1_8", 1)).Buttons)
	require.Empty(t, relayResult(pick, strings.Replace(picked, "private-pick", "private-grid", 1)).Buttons)
	require.Empty(t, relayResult(pick, shortPick).Buttons)
	require.Empty(t, relayResult(pick, grid).Buttons, "a picked image is not another initial grid")
	require.Empty(t, relayResult(input, strings.Replace(grid, "amx1_8", "amx1_7", 1)).Buttons)
	require.Empty(t, relayResult(input, strings.Replace(grid, `"amx1_4","amx1_5"`, `"amx1_5","amx1_4"`, 1)).Buttons)
	require.Empty(t, relayResult(input, strings.Replace(grid, `,"amx1_8"`, "", 1)).Buttons)
	require.Empty(t, relayResult(input, strings.Replace(grid, "private-grid", "", 1)).Buttons)
	for _, action := range []string{"variation3", "reroll"} {
		next := relayResult(buttonRequest(parent.ID, action), strings.Replace(grid, "private-grid", "next-grid", 1))
		require.Equal(t, parent.Buttons, next.Buttons)
		require.Equal(t, []string{"upscale_subtle"}, relayResult(buttonRequest(next.ID, "upsample2"), picked).Buttons)
	}
	// A named action can return an indexed grid. Its next U/V and reroll
	// operations must target that grid, not the original pick.
	named := relayResult(pick, `{"task_id":"private-single","buttons":["low_variation","high_variation","reroll","pan_left","pan_right","pan_up","pan_down","zoom_out_2","zoom_out_1_5"],"data":[{"url":"https://images.example/single"}]}`)
	require.Len(t, named.Buttons, 9)
	for _, button := range named.Buttons {
		action := buttonRequest(named.ID, button)
		c, _ := midjourneyContext(t, action, "application/json")
		info := midjourneyInfo(t, c)
		require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "private-single", "button": button}, helper.MidjourneyImage(c).JSON)
		_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
		require.NoError(t, err)
		require.Equal(t, "relax", trace.MatchedTier)
		next := relayResult(action, strings.Replace(grid, "private-grid", "extended-grid", 1))
		require.Equal(t, parent.Buttons, next.Buttons, button)
		c, _ = midjourneyContext(t, buttonRequest(next.ID, "variation1"), "application/json")
		midjourneyInfo(t, c)
		require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "extended-grid", "button": "amx1_5"}, helper.MidjourneyImage(c).JSON)
		selected := relayResult(buttonRequest(next.ID, "upsample1"), picked)
		if strings.HasPrefix(button, "pan_") || strings.HasPrefix(button, "zoom_") {
			require.Empty(t, selected.Buttons, "pan and zoom may change model versions")
		} else {
			require.Equal(t, []string{"upscale_subtle"}, selected.Buttons)
		}
	}
	single := relayResult(pick, `{"task_id":"private-single","buttons":["upscale_subtle"],"data":[{"url":"https://images.example/single"}]}`)
	c, _ := midjourneyContext(t, buttonRequest(single.ID, "upscale_subtle"), "application/json")
	midjourneyInfo(t, c)
	require.Equal(t, map[string]any{"model": "Midjourney", "task_id": "private-single", "button": "upscale_subtle"}, helper.MidjourneyImage(c).JSON)
}

func TestMidjourneyV9Prompt(t *testing.T) {
	for _, flag := range []string{"--hd", "--thinking", "--draft", "--q 1", "--quality=0.5", "--p", "--personalize", "--personalise", "--PROFILE=x"} {
		c, _ := midjourneyContext(t, `{"model":"Midjourney","prompt":"cup `+flag+` --v 9"}`, "application/json")
		_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		assert.Error(t, err, flag)
	}
	for _, tc := range []struct{ fields, suffix, inline string }{
		{`"size":"auto","raw":false`, "", " --v 9"},
		{`"version":"9","size":"3:2","stylize":0,"seed":4294967295,"raw":true,"tile":true,"no":["text","logo"]`,
			" --v 9 --ar 3:2 --s 0 --seed 4294967295 --raw --tile --no text, logo", ""},
		{`"version":"9","no":"🐱","chaos":10,"weird":25,"stop":80`, " --v 9 --no xx --chaos 10 --weird 25 --stop 80", ""},
	} {
		// A supplementary character consumes two UTF-16 units.
		prompt := "🐱" + strings.Repeat("a", 6000-2-len(tc.suffix)-len(tc.inline)) + tc.inline
		for _, extra := range []string{"", "x"} {
			c, _ := midjourneyContext(t, `{"model":"Midjourney","prompt":"`+extra+prompt+`",`+tc.fields+`}`, "application/json")
			_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
			if extra == "" {
				require.NoError(t, err, tc.fields)
			} else {
				require.ErrorContains(t, err, "6000", tc.fields)
			}
		}
	}
	c, _ := midjourneyContext(t, `{"model":"Midjourney","prompt":"`+strings.Repeat("a", 6001)+` --draft --q 1 --p","version":"8.2","mode":"turbo"}`, "application/json")
	midjourneyInfo(t, c)
}

func TestMidjourneyInvalidGeneration(t *testing.T) {
	for _, fields := range []string{
		`"prompt":""`, `"prompt":"cup --raw --fast"`, `"prompt":"cup --v"`, `"prompt":"cup --v 7 --niji 6"`,
		`"prompt":"cup --v 7","version":"8.2"`, `"prompt":"cup","version":"10"`, `"prompt":"cup","mode":"free"`,
		`"prompt":"cup","version":"9","mode":"turbo"`, `"prompt":"cup --v 9","mode":"turbo"`, `"prompt":"cup --version=9","mode":"turbo"`,
		`"prompt":"cup","niji_version":"9"`, `"prompt":"cup --niji 9"`, `"prompt":"cup","version":"9","niji_version":"8"`,
		`"prompt":"cup --v 9","version":"9"`, `"prompt":"cup --v 9 --version=9"`, `"prompt":"cup --niji 8 --v 9"`,
		`"prompt":"cup","version":"9","quality":"1"`, `"prompt":"cup","version":"9","draft":true`, `"prompt":"cup --v 9","no":"text --p"`,
		`"prompt":"cup","n":0`, `"prompt":"cup","n":2`, `"prompt":"cup","parameters":{"n":2}`, `"prompt":"cup","stream":false`,
		`"prompt":"cup","size":"0:1"`, `"prompt":"cup","mask":"x"`, `"prompt":"cup","image":"https://example.com/input.png"`,
		`"prompt":"cup","stop":9`, `"prompt":"cup","chaos":101`, `"prompt":"cup","seed":4294967296`, `"prompt":"cup","raw":"false"`,
	} {
		c, _ := midjourneyContext(t, `{"model":"Midjourney",`+fields+`}`, "application/json")
		_, err := helper.GetAndValidOpenAIImageRequest(c, relayconstant.RelayModeImagesGenerations)
		require.Error(t, err, fields)
	}
}

func TestMidjourneySingleSubmissionAndTimeout(t *testing.T) {
	require.NoError(t, i18n.Init())
	service.InitHttpClient()
	task := service.MidjourneyImageTask{ID: "private", UserID: 43, ChannelID: 8, Group: "default", Mode: "turbo", Buttons: []string{"reroll"}}
	token, err := task.Seal()
	require.NoError(t, err)
	task.IndexedGrid = true
	task.Buttons = []string{"upsample1", "upsample2", "upsample3", "upsample4", "variation1", "variation2", "variation3", "variation4"}
	gridToken, err := task.Seal()
	require.NoError(t, err)
	legacy, _ := midjourneyContext(t, fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"reroll"}`, gridToken), "application/json")
	_, err = helper.GetAndValidOpenAIImageRequest(legacy, relayconstant.RelayModeImagesGenerations)
	require.Error(t, err, "legacy grids must not gain a new paid action")
	task.Buttons = append(task.Buttons, "reroll")
	fullToken, err := task.Seal()
	require.NoError(t, err)
	hdTask := service.MidjourneyImageTask{ID: "private-single", UserID: 43, ChannelID: 8, Group: "default", Mode: "fast", V7: true, IndexedPick: true, Buttons: []string{"upscale_subtle"}}
	hdToken, err := hdTask.Seal()
	require.NoError(t, err)
	hdTask.IndexedPick = false
	hdTask.Buttons = []string{"upscale_creative"}
	communityToken, err := hdTask.Seal()
	require.NoError(t, err)
	var edit bytes.Buffer
	form := multipart.NewWriter(&edit)
	for key, value := range map[string]string{"model": "Midjourney", "prompt": "cup", "version": "9", "mode": "fast", "raw": "false", "seed": "0", "n": "1"} {
		require.NoError(t, form.WriteField(key, value))
	}
	for i := 0; i < 2; i++ {
		part, err := form.CreateFormFile("image", "test.png")
		require.NoError(t, err)
		_, err = io.WriteString(part, "\x89PNG\r\n\x1a\nfixture")
		require.NoError(t, err)
	}
	require.NoError(t, form.Close())
	generation := `{"model":"Midjourney","prompt":"cup","version":"8.2","size":"3:2","stylize":0,"raw":false,"seed":4294967295,"no":["logo","text"]}`
	v9 := `{"model":"Midjourney","prompt":"cup","version":"9"}`
	v9Fast := `{"model":"Midjourney","prompt":"cup --v 9","mode":"fast"}`
	v9Relax := `{"model":"Midjourney","prompt":"cup --version=9","mode":"relax"}`
	for _, tc := range []struct{ name, body, contentType, expected, tier string }{
		{"generation", generation, "application/json", generation, "relax"},
		{"V9 default mode", v9, "application/json", v9, "relax"},
		{"V9 fast", v9Fast, "application/json", v9Fast, "fast"},
		{"V9 relax", v9Relax, "application/json", v9Relax, "relax"},
		{"edit", edit.String(), form.FormDataContentType(), "", "fast"},
		{"button", fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"reroll"}`, token), "application/json", `{"model":"Midjourney","button":"reroll","task_id":"private"}`, "turbo"},
		{"indexed U1", fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"upsample1"}`, gridToken), "application/json", `{"model":"Midjourney","button":"amx1_0","task_id":"private"}`, "pick"},
		{"indexed reroll", fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"reroll"}`, fullToken), "application/json", `{"model":"Midjourney","button":"amx1_4","task_id":"private"}`, "turbo"},
		{"indexed HD", fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"upscale_subtle"}`, hdToken), "application/json", `{"model":"Midjourney","button":"amx1_0","task_id":"private-single"}`, "hd_fast"},
		{"community creative HD", fmt.Sprintf(`{"model":"Midjourney","task_id":%q,"button":"upscale_creative"}`, communityToken), "application/json", `{"model":"Midjourney","button":"upscale_creative","task_id":"private-single"}`, "hd_fast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := make(chan bool, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received <- true
				if tc.name == "edit" {
					assert.NoError(t, r.ParseMultipartForm(1<<20))
					assert.Len(t, r.MultipartForm.File["image"], 2)
					assert.Equal(t, "9", r.FormValue("version"))
					assert.Equal(t, "false", r.FormValue("raw"))
					assert.Equal(t, "0", r.FormValue("seed"))
				} else {
					data, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.JSONEq(t, tc.expected, string(data))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusGatewayTimeout)
				_, _ = io.WriteString(w, `{"error":{"code":"task_timeout","message":"timeout"}}`)
			}))
			defer server.Close()
			c, _ := midjourneyContext(t, tc.body, tc.contentType)
			if tc.name == "community creative HD" {
				c.Set(common.CommunityWalletUserKey, 43)
			}
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			common.SetContextKey(c, constant.ContextKeyChannelKey, "fixture")
			info := midjourneyInfo(t, c)
			_, trace, err := billingexpr.RunExprWithRequest(midjourneyTiers, billingexpr.TokenParams{}, *info.BillingRequestInput)
			require.NoError(t, err)
			require.Equal(t, tc.tier, trace.MatchedTier)
			apiErr := ImageHelper(c, info)
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusGatewayTimeout, apiErr.StatusCode, apiErr.Error())
			require.Equal(t, "stop", service.DecideRelayRetry(c, apiErr, 3).Action)
			require.Len(t, received, 1)
		})
	}
}
