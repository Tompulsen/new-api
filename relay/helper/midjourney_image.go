package helper

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const midjourneyContextKey = "midjourney_image_request"
const midjourneyFileLimit = 6 << 20
const midjourneyReferenceLimit = 8 << 20

// Keep validated provider fields outside the shared image DTO. In particular,
// never forward the DTO's unvalidated Extra map, even in passthrough mode.
type MidjourneyImageRequest struct {
	Mode, Button string
	V7, V9       bool
	JSON         map[string]any // nil for multipart edits
}

func MidjourneyImage(c *gin.Context) *MidjourneyImageRequest {
	value, _ := c.Get(midjourneyContextKey)
	request, _ := value.(*MidjourneyImageRequest)
	return request
}

// The documented grid order places reroll between the four picks and the
// four variations. Never use the position in a task's filtered button list.
var midjourneyGridButtons = []string{
	"upsample1", "upsample2", "upsample3", "upsample4", "reroll",
	"variation1", "variation2", "variation3", "variation4",
}

// Verified against a single pick. Holes are unverified or unavailable actions;
// filtering the visible buttons must never change the provider slot number.
var midjourneyPickButtons = [15]string{
	0: "upscale_subtle",
	2: "low_variation", 3: "high_variation",
	5: "zoom_out_2", 6: "zoom_out_1_5",
	8: "pan_left", 9: "pan_right", 10: "pan_up", 11: "pan_down",
}

func indexedMidjourneyButtons(buttons []string, count int) bool {
	if len(buttons) != count {
		return false
	}
	for i, button := range buttons {
		if button != "amx1_"+strconv.Itoa(i) {
			return false
		}
	}
	return true
}

// ResolveResultButtons translates only complete layouts on the expected
// result type. Named buttons pass through to the task's normal allowlist.
func (mj *MidjourneyImageRequest) ResolveResultButtons(task *service.MidjourneyImageTask, community, single bool) string {
	task.V7 = mj.V7
	switch mj.Button {
	case "upsample1", "upsample2", "upsample3", "upsample4":
		if task.ID == mj.JSON["task_id"] {
			return "same_task"
		}
		if !single {
			return "multiple_images"
		}
		// Picks and HD results can share a button layout. The action above
		// distinguishes them; still exclude a grid returned as one preview.
		if indexedMidjourneyButtons(task.Buttons, len(midjourneyGridButtons)) ||
			slices.ContainsFunc(task.Buttons, func(name string) bool {
				return strings.HasPrefix(name, "upsample") || strings.HasPrefix(name, "variation")
			}) {
			return "grid_preview"
		}
		if (community || mj.V7) && indexedMidjourneyButtons(task.Buttons, len(midjourneyPickButtons)) {
			task.IndexedPick = true
			task.Buttons = nil
			for _, action := range midjourneyPickButtons {
				if action != "" && (community || action == "upscale_subtle") {
					task.Buttons = append(task.Buttons, action)
				}
			}
			return "indexed_pick_actions"
		}
		if len(task.Buttons) > 0 && indexedMidjourneyButtons(task.Buttons, len(task.Buttons)) {
			return "indexed_pick"
		}
		return "single_pick"
	case "pan_left", "pan_right", "pan_up", "pan_down", "zoom_out_2", "zoom_out_1_5":
		// Pan and zoom can switch model versions on the resulting grid.
		task.V7 = false
	case "", "reroll", "variation1", "variation2", "variation3", "variation4", "low_variation", "high_variation":
	default:
		return "provider_only"
	}
	if indexedMidjourneyButtons(task.Buttons, len(midjourneyGridButtons)) {
		task.IndexedGrid = true
		task.Buttons = slices.Clone(midjourneyGridButtons)
		return "indexed_grid"
	}
	return "provider_only"
}

var midjourneyNumbers = map[string][2]uint64{
	"n": {1, 1}, "stylize": {0, 1000}, "chaos": {0, 100}, "weird": {0, 3000},
	"seed": {0, 4294967295}, "stop": {10, 100},
}

var midjourneySize = regexp.MustCompile(`^(auto|[1-9][0-9]*[:x][1-9][0-9]*)$`)

func validateMidjourneyImage(c *gin.Context, req *dto.ImageRequest, relayMode int) error {
	if origin := common.GetContextKeyString(c, constant.ContextKeyOriginalModel); origin != "" && origin != req.Model {
		return errors.New("Midjourney model mismatch")
	}
	group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	autoGroup := common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
	if group == "" || (group == "auto") != (autoGroup != "") {
		return errors.New("invalid Midjourney group")
	}
	fields := map[string]any{}
	mj := &MidjourneyImageRequest{Mode: "relax"}
	switch {
	case relayMode == relayconstant.RelayModeImagesEdits && c.Request.MultipartForm != nil:
		form := c.Request.MultipartForm
		if err := validateMidjourneyUploads(form); err != nil {
			return err
		}
		for key, values := range form.Value {
			if len(values) != 1 || key == "image" || key == "images" {
				return errors.New("invalid Midjourney form fields")
			}
			value := values[0]
			if _, numeric := midjourneyNumbers[key]; numeric {
				number, err := strconv.ParseUint(value, 10, 32)
				if err != nil {
					return fmt.Errorf("invalid Midjourney %s", key)
				}
				fields[key] = float64(number)
			} else if key == "raw" || key == "tile" {
				if value != "true" && value != "false" {
					return fmt.Errorf("invalid Midjourney %s", key)
				}
				fields[key] = value == "true"
			} else {
				fields[key] = value
			}
		}
	case relayMode == relayconstant.RelayModeImagesGenerations && isJSONContentType(c.ContentType()):
		if err := common.UnmarshalBodyReusableNoCopy(c, &fields); err != nil {
			return err
		}
		mj.JSON = fields
	default:
		return errors.New("Midjourney expects JSON generations or multipart edits")
	}
	if fields["model"] != service.MidjourneyImageModel {
		return errors.New("invalid Midjourney model")
	}
	if n, exists := fields["n"]; exists && n != float64(1) {
		return errors.New("Midjourney requires n=1")
	}
	_, hasTask := fields["task_id"]
	_, hasButton := fields["button"]
	if hasTask || hasButton {
		if mj.JSON == nil {
			return errors.New("Midjourney buttons require JSON generations")
		}
		for name := range fields {
			if name != "model" && name != "task_id" && name != "button" && name != "n" && !(name == "prompt" && fields[name] == "") {
				return errors.New("unexpected Midjourney button parameter")
			}
		}
		token, _ := fields["task_id"].(string)
		button, _ := fields["button"].(string)
		task, err := service.OpenMidjourneyImageTask(c, token)
		if err != nil || task.AutoGroup != autoGroup || task.ChannelID != common.GetContextKeyInt(c, constant.ContextKeyChannelId) ||
			!slices.Contains(task.AvailableButtons(c.GetInt(common.CommunityWalletUserKey) == task.UserID), button) {
			return errors.New("invalid Midjourney task or button")
		}
		mj.Mode, mj.Button, mj.V7 = task.Mode, button, task.V7
		if task.IndexedGrid || task.IndexedPick {
			// Preserve the canonical button for billing; only translate the wire value.
			layout := midjourneyGridButtons
			if task.IndexedPick {
				layout = midjourneyPickButtons[:]
			}
			index := slices.Index(layout, button)
			if index < 0 {
				return errors.New("invalid Midjourney indexed button")
			}
			button = "amx1_" + strconv.Itoa(index)
		}
		mj.JSON = map[string]any{"model": req.Model, "task_id": task.ID, "button": button}
	} else {
		if err := mj.validateGeneration(fields, req.Prompt); err != nil {
			return err
		}
	}
	c.Set(midjourneyContextKey, mj)
	return nil
}

func (mj *MidjourneyImageRequest) validateGeneration(fields map[string]any, prompt string) error {
	if strings.TrimSpace(prompt) == "" || utf8.RuneCountInString(prompt) > 9000 {
		return errors.New("Midjourney requires a prompt of 1 to 9000 characters")
	}
	var imageCount, imageBytes int
	for name, value := range fields {
		invalid := fmt.Errorf("invalid Midjourney parameter: %s", name)
		if bounds, ok := midjourneyNumbers[name]; ok {
			number, ok := value.(float64)
			if !ok || number < float64(bounds[0]) || number > float64(bounds[1]) || number != float64(uint64(number)) {
				return invalid
			}
			continue
		}
		text, _ := value.(string)
		switch name {
		case "model", "prompt":
		case "mode":
			if text != "relax" && text != "fast" && text != "turbo" {
				return invalid
			}
			mj.Mode = text
		case "version", "niji_version":
			if !validMidjourneyVersion(name, text) || fields["version"] != nil && fields["niji_version"] != nil {
				return invalid
			}
		case "size":
			if !midjourneySize.MatchString(text) {
				return invalid
			}
		case "response_format":
			if text != "url" && text != "b64_json" {
				return invalid
			}
		case "raw", "tile":
			if _, ok := value.(bool); !ok {
				return invalid
			}
		case "image", "images", "no":
			values, array := value.([]any)
			if !array {
				values = []any{value}
			}
			if len(values) == 0 {
				return invalid
			}
			for _, item := range values {
				str, ok := item.(string)
				if !ok || strings.TrimSpace(str) == "" {
					return invalid
				}
				if name == "no" {
					continue
				}
				imageCount++
				prefix, data, found := strings.Cut(str, ",")
				if imageCount > 4 || !found || !slices.Contains([]string{"data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64"}, prefix) ||
					data == "" || base64.StdEncoding.DecodedLen(len(data)) > min(midjourneyFileLimit, midjourneyReferenceLimit-imageBytes)+2 {
					return invalid
				}
				decoded, err := base64.StdEncoding.DecodeString(data)
				imageBytes += len(decoded)
				if err != nil || len(decoded) > midjourneyFileLimit || imageBytes > midjourneyReferenceLimit || "data:"+http.DetectContentType(decoded)+";base64" != prefix {
					return invalid
				}
			}
		default:
			return invalid
		}
	}
	return mj.validatePrompt(prompt, fields)
}

func validMidjourneyVersion(name, value string) bool {
	if name == "niji_version" {
		return value == "8" || value == "7" || value == "6"
	}
	return value == "9" || value == "8.2" || value == "8.1" || value == "7" || value == "6.1"
}

func (mj *MidjourneyImageRequest) validatePrompt(prompt string, fields map[string]any) error {
	aliases := map[string]string{"ar": "size", "aspect": "size", "s": "stylize", "c": "chaos", "w": "weird", "v": "version", "niji": "niji_version"}
	version, niji := fields["version"], fields["niji_version"]
	var unsupportedV9 bool
	tokens := strings.Fields(prompt)
	for i, token := range tokens {
		if !strings.HasPrefix(token, "--") {
			continue
		}
		name, value, assigned := strings.Cut(strings.ToLower(token[2:]), "=")
		if !assigned && i+1 < len(tokens) {
			value = tokens[i+1]
		}
		if canonical := aliases[name]; canonical != "" {
			name = canonical
		}
		switch name {
		case "relax", "fast", "turbo", "hd":
			return errors.New("unsupported Midjourney prompt flag")
		case "q", "quality":
			if value == "2" || value == "4" {
				return errors.New("unsupported Midjourney quality")
			}
			unsupportedV9 = true
		case "thinking", "draft", "p", "personalize", "personalise", "personalization", "personalisation", "profile", "profiles":
			unsupportedV9 = true
		case "version", "niji_version":
			if version != nil || niji != nil || !validMidjourneyVersion(name, value) {
				return errors.New("invalid or duplicate Midjourney prompt version")
			}
			if name == "version" {
				version = value
			} else {
				niji = value
			}
		case "size", "stylize", "chaos", "weird", "seed", "stop", "raw", "tile", "no":
			if fields[name] != nil {
				return errors.New("duplicate Midjourney prompt parameter")
			}
		}
	}
	mj.V7, mj.V9 = version == "7", version == "9"
	if mj.V9 {
		if mj.Mode == "turbo" || unsupportedV9 {
			return errors.New("unsupported Midjourney V9 mode or prompt flag")
		}
		return validateMidjourneyV9Length(prompt, fields)
	}
	return nil
}

// Count the final prompt in UTF-16 units. Inline flags are already in prompt;
// only structured fields that become prompt flags add to the limit.
func validateMidjourneyV9Length(prompt string, fields map[string]any) error {
	units := 0
	countText := func(text string) {
		for _, r := range text {
			units += utf16.RuneLen(r)
		}
	}
	countText(prompt)
	for name, value := range fields {
		switch name {
		case "version":
			units += len(" --v 9")
		case "size":
			if value != "auto" {
				units += len(" --ar ") + len(value.(string))
			}
		case "stylize", "chaos", "weird", "stop", "seed":
			if name == "stylize" {
				name = "s"
			}
			units += len(" -- ") + len(name) + len(strconv.FormatUint(uint64(value.(float64)), 10))
		case "raw", "tile":
			if value == true {
				units += len(" --") + len(name)
			}
		case "no":
			values, array := value.([]any)
			if !array {
				values = []any{value}
			}
			units += len(" --no ") + (len(values)-1)*len(", ")
			for _, item := range values {
				text := item.(string)
				for token := range strings.FieldsSeq(text) {
					if strings.HasPrefix(token, "--") {
						return errors.New("invalid Midjourney V9 exclusion")
					}
				}
				countText(text)
			}
		}
	}
	if units > 6000 {
		return errors.New("Midjourney V9 prompt with parameters exceeds 6000 UTF-16 units")
	}
	return nil
}

func validateMidjourneyUploads(form *multipart.Form) error {
	if len(form.File) != 1 {
		return errors.New("Midjourney edits require image files")
	}
	for name, files := range form.File {
		if name != "image" && name != "image[]" && name != "images" || len(files) < 1 || len(files) > 4 {
			return errors.New("Midjourney edits require 1 to 4 images")
		}
		var total int64
		for _, file := range files {
			total += file.Size
			if total > midjourneyReferenceLimit || file.Size <= 0 || file.Size > midjourneyFileLimit {
				return errors.New("Midjourney reference images must fit in 6 MiB each and 8 MiB total")
			}
			src, err := file.Open()
			if err != nil {
				return err
			}
			header, err := io.ReadAll(io.LimitReader(src, 512))
			_ = src.Close()
			if err != nil || !slices.Contains([]string{"image/jpeg", "image/png", "image/webp"}, http.DetectContentType(header)) {
				return errors.New("unsupported Midjourney image type")
			}
		}
		if name != "image" {
			delete(form.File, name)
			form.File["image"] = files
		}
		break
	}
	return nil
}
