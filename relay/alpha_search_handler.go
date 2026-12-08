package relay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func AlphaSearchHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)

	switch info.ChannelType {
	case constant.ChannelTypeSub2API,
		constant.ChannelTypeNewAPI,
		constant.ChannelTypeCodex,
		constant.ChannelTypeAdvancedCustom:
	default:
		// Provider plugin channels serve the paths of their relay routes.
		if info.ApiType != constant.APITypeProviderPlugin {
			// Allow retry onto another channel that may support this endpoint.
			return types.NewError(
				errors.New("channel does not support /v1/alpha/search"),
				types.ErrorCodeInvalidRequest,
			)
		}
	}

	request, ok := info.Request.(*dto.AlphaSearchRequest)
	if !ok {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("invalid request type, expected *dto.AlphaSearchRequest, got %T", info.Request),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	err := helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}

	jsonData, err := buildAlphaSearchRequestBody(request.RawBody, info.OriginModelName, info.UpstreamModelName)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}

	if jsonData, newAPIError = requestplugin.Outbound(c, info, jsonData); newAPIError != nil {
		return newAPIError
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return newAPIErrorFromParamOverride(err)
		}
	}
	if newAPIError = requestplugin.Egress(c, info, jsonData); newAPIError != nil {
		return newAPIError
	}

	logger.LogDebug(c, "requestBody: %s", jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer closer.Close()

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	resp, err := adaptor.DoRequest(c, info, body)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")
	httpResp, ok := resp.(*http.Response)
	if !ok || httpResp == nil {
		return types.NewOpenAIError(errors.New("invalid http response"), types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return newAPIError
	}

	if apiErr := writeAlphaSearchResponse(c, httpResp); apiErr != nil {
		service.ResetStatusCode(apiErr, statusCodeMappingStr)
		return apiErr
	}

	// Upstream alpha search returns no usage; bill one web_search_preview call.
	info.SetBillableToolCount(dto.BuildInToolWebSearchPreview, 1)

	usage := &dto.Usage{}
	service.PostTextConsumeQuota(c, info, usage, nil)
	return nil
}

// Standalone search returns one JSON response. Spool large replies so that a late
// error member can be caught before sending results, without a response size cap.
func writeAlphaSearchResponse(c *gin.Context, resp *http.Response) *types.NewAPIError {
	const memoryWindow = 1 << 20
	prefix, err := io.ReadAll(io.LimitReader(resp.Body, memoryWindow+1))
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	var source io.ReaderAt = bytes.NewReader(prefix)
	size := int64(len(prefix))
	if len(prefix) > memoryWindow {
		path, file, err := common.CreateDiskCacheFile(common.DiskCacheTypeFile)
		if err != nil {
			return types.NewError(err, types.ErrorCodeReadResponseBodyFailed, types.ErrOptionWithSkipRetry())
		}
		defer os.Remove(path)
		defer file.Close()
		size, err = io.Copy(file, io.MultiReader(bytes.NewReader(prefix), resp.Body))
		if err != nil {
			return types.NewError(err, types.ErrorCodeReadResponseBodyFailed, types.ErrOptionWithSkipRetry())
		}
		source = file
	}
	if size > 0 {
		valid, err := ojson.ValidReader(io.NewSectionReader(source, 0, size))
		if err != nil || !valid {
			return types.NewOpenAIError(errors.New("invalid search JSON response"), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
		}
		fields, err := ojson.GetManyReaderAt(source, size, "error", "status_code", "status")
		if err != nil {
			return types.NewError(err, types.ErrorCodeReadResponseBodyFailed, types.ErrOptionWithSkipRetry())
		}
		if apiErr := service.EmbeddedUpstreamErrorFields(fields[0], fields[1], fields[2]); apiErr != nil {
			if size <= memoryWindow {
				apiErr.UpstreamBody = string(prefix)
			} else {
				apiErr.UpstreamBody = fields[0].Raw
			}
			return apiErr
		}
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		c.Writer.Header().Set("Content-Type", contentType)
	}
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err = io.Copy(c.Writer, io.NewSectionReader(source, 0, size)); err != nil {
		return types.NewError(err, types.ErrorCodeDoRequestFailed, types.ErrOptionWithSkipRetry())
	}
	return nil
}

// buildAlphaSearchRequestBody returns RawBody unchanged unless the model was
// mapped, in which case only the "model" field is rewritten so unknown fields
// are preserved.
func buildAlphaSearchRequestBody(rawBody []byte, originModel, upstreamModel string) ([]byte, error) {
	if len(rawBody) == 0 {
		return nil, errors.New("empty alpha search request body")
	}
	if upstreamModel == "" || upstreamModel == originModel {
		return rawBody, nil
	}
	if !ojson.ValidBytes(rawBody) || !ojson.GetBytesNoCopy(rawBody, "@this").IsObject() {
		return nil, errors.New("alpha search request body must be a JSON object")
	}
	body := ojson.NewDoc(rawBody)
	if err := relaycommon.SetJSONMember(body, "", "model", upstreamModel); err != nil {
		return nil, err
	}
	return body.Bytes(), nil
}
