package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// The OpenAI Images route is independent of the older /mj/ proxy.
const MidjourneyImageModel = "Midjourney"
const midjourneyTaskPrefix = "mj1_"

var errMidjourneyTask = errors.New("invalid or unavailable Midjourney task")

type MidjourneyImageTask struct {
	UserID    int      `json:"u"`
	ChannelID int      `json:"c"`
	Group     string   `json:"g"`
	AutoGroup string   `json:"a,omitempty"`
	ID        string   `json:"id"`
	Mode      string   `json:"m"`
	Buttons   []string `json:"b"`
	// Keep opaque button layouts and the original V7 selection in the sealed
	// task. Older grids without version evidence still allow their U/V actions.
	IndexedGrid bool `json:"i,omitempty"`
	V7          bool `json:"v7,omitempty"`
	IndexedPick bool `json:"up,omitempty"`
	// Old "h" handles assumed a different (ten-slot) layout. The old "p"
	// flag signalled a community pick, not support for any particular action.
	LegacyIndexedUpscale bool `json:"h,omitempty"`
}

// The same allowlist controls both the response and subsequent requests.
// Keep the direct API's version restriction on indexed actions.
func (task *MidjourneyImageTask) AvailableButtons(community bool) []string {
	if task.LegacyIndexedUpscale {
		return nil
	}
	if task.IndexedPick && !community {
		if task.V7 && slices.Contains(task.Buttons, "upscale_subtle") {
			return []string{"upscale_subtle"}
		}
		return nil
	}
	return task.Buttons
}

func midjourneyTaskCipher() (cipher.AEAD, error) {
	if common.CryptoSecret == "" {
		return nil, errMidjourneyTask
	}
	key := sha256.Sum256([]byte("new-api:midjourney-image:v1\x00" + common.CryptoSecret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Seal returns a portable task handle, valid across replicas sharing CRYPTO_SECRET.
// Keep only canonical action names in Buttons.
func (task *MidjourneyImageTask) Seal() (string, error) {
	if task.UserID <= 0 || task.ChannelID <= 0 || strings.TrimSpace(task.ID) == "" || len(task.ID) > 2048 ||
		task.Group == "" || (task.Group == "auto") != (task.AutoGroup != "") {
		return "", errMidjourneyTask
	}
	var allowed []string
	for _, button := range task.Buttons {
		switch button {
		case "upsample1", "upsample2", "upsample3", "upsample4", "variation1", "variation2", "variation3", "variation4",
			"reroll", "low_variation", "high_variation", "zoom_out_2", "zoom_out_1_5", "pan_left", "pan_right",
			"pan_up", "pan_down", "upscale_subtle", "upscale_creative":
			if !slices.Contains(allowed, button) {
				allowed = append(allowed, button)
			}
		}
	}
	task.Buttons = allowed
	body, err := common.Marshal(task)
	if err != nil {
		return "", err
	}
	aead, err := midjourneyTaskCipher()
	if err != nil {
		return "", err
	}
	token := midjourneyTaskPrefix + base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nil, body, nil))
	if len(token) > 4096 {
		return "", errMidjourneyTask
	}
	return token, nil
}

func OpenMidjourneyImageTask(c *gin.Context, token string) (*MidjourneyImageTask, error) {
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	if userID <= 0 || len(token) > 4096 || !strings.HasPrefix(token, midjourneyTaskPrefix) || strings.ContainsAny(token, "\r\n") {
		return nil, errMidjourneyTask
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(token[len(midjourneyTaskPrefix):])
	if err != nil {
		return nil, errMidjourneyTask
	}
	aead, err := midjourneyTaskCipher()
	if err != nil {
		return nil, err
	}
	body, err := aead.Open(nil, nil, data, nil)
	var task MidjourneyImageTask
	if err != nil || common.Unmarshal(body, &task) != nil || task.UserID != userID ||
		task.Group == "" || task.Group != common.GetContextKeyString(c, constant.ContextKeyUsingGroup) {
		return nil, errMidjourneyTask
	}
	if task.Group == "auto" && !slices.Contains(GetRequestAutoGroups(c, common.GetContextKeyString(c, constant.ContextKeyUserGroup)), task.AutoGroup) {
		return nil, errMidjourneyTask
	}
	return &task, nil
}

// PinMidjourneyImageTask runs after token model checks. Origin pins must not
// bypass the caller's current group permissions or a conflicting token pin.
func PinMidjourneyImageTask(c *gin.Context) error {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return err
	}
	fields, err := common.ReadBodyJSONFields(storage, "task_id")
	if err != nil || !fields[0].Exists() {
		return err
	}
	task, err := OpenMidjourneyImageTask(c, fields[0].String())
	if err != nil {
		return err
	}
	constraints := GetChannelConstraints(c)
	if pin, pinned, _ := constraints.ResolvedPin(); pinned && pin.ChannelId != task.ChannelID {
		return errMidjourneyTask
	}
	// A channel may serve multiple groups with different prices. Keep the
	// exact original group even if the token's auto-group order has changed.
	group := task.Group
	if task.Group == "auto" {
		group = task.AutoGroup
	}
	if !model.IsChannelEnabledForGroupModel(group, MidjourneyImageModel, task.ChannelID) {
		return errMidjourneyTask
	}
	if task.Group == "auto" {
		common.SetContextKey(c, constant.ContextKeyAutoGroup, task.AutoGroup)
	}
	constraints.AddPin(dto.ChannelPin{ChannelId: task.ChannelID, Source: dto.PinSourceOriginTask, Rank: dto.PinRankOriginTask, RetryMode: dto.PinRetrySingleAttempt})
	return nil
}
