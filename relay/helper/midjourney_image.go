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
	JSON         map[string]any // nil for multipart edits
}

func MidjourneyImage(c *gin.Context) *MidjourneyImageRequest {
	value, _ := c.Get(midjourneyContextKey)
	request, _ := value.(*MidjourneyImageRequest)
	return request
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
		if err != nil || task.AutoGroup != autoGroup || task.ChannelID != common.GetContextKeyInt(c, constant.ContextKeyChannelId) || !slices.Contains(task.Buttons, button) {
			return errors.New("invalid Midjourney task or button")
		}
		mj.Mode, mj.Button = task.Mode, button
		if task.IndexedGrid {
			// Index aliases resolve to names the provider rejects on opaque grids.
			// Keep the canonical billing button above and send the original slot.
			button = map[string]string{
				"upsample1": "amx1_0", "upsample2": "amx1_1", "upsample3": "amx1_2", "upsample4": "amx1_3",
				"variation1": "amx1_5", "variation2": "amx1_6", "variation3": "amx1_7", "variation4": "amx1_8",
			}[button]
			if button == "" {
				return errors.New("invalid Midjourney grid button")
			}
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
	return validateMidjourneyPrompt(prompt, fields)
}

func validMidjourneyVersion(name, value string) bool {
	if name == "niji_version" {
		return value == "8" || value == "7" || value == "6"
	}
	return value == "8.2" || value == "8.1" || value == "7" || value == "6.1"
}

func validateMidjourneyPrompt(prompt string, fields map[string]any) error {
	aliases := map[string]string{"ar": "size", "aspect": "size", "s": "stylize", "c": "chaos", "w": "weird", "v": "version", "niji": "niji_version"}
	version := fields["version"] != nil || fields["niji_version"] != nil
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
		case "version", "niji_version":
			if version || !validMidjourneyVersion(name, value) {
				return errors.New("invalid or duplicate Midjourney prompt version")
			}
			version = true
		case "size", "stylize", "chaos", "weird", "seed", "stop", "raw", "tile", "no":
			if fields[name] != nil {
				return errors.New("duplicate Midjourney prompt parameter")
			}
		}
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
