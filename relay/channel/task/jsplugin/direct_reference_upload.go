package jsplugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

var directUploadID = regexp.MustCompile(`^upl_[a-f0-9]{32}$`)

type uploadAuthorization struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	ContentLength int               `json:"content_length"`
	ExpiresAt     int64             `json:"expires_at"`
}

type directUploadSession struct {
	UploadID      string              `json:"upload_id"`
	MediaID       string              `json:"media_id"`
	State         string              `json:"state"`
	Mode          string              `json:"mode"`
	PartSize      int                 `json:"part_size"`
	PartCount     int                 `json:"part_count"`
	Authorization uploadAuthorization `json:"authorization"`
	Error         directUploadProblem `json:"error"`
}

type directUploadProblem struct {
	Code      string `json:"code"`
	Retryable *bool  `json:"retryable"`
	Delay     int64  `json:"retry_after_seconds"`
}

func (p directUploadProblem) mediaPending() bool {
	return p.Code == "media_upload_incomplete" || p.Code == "media_verification_pending"
}

func (p directUploadProblem) retryDelay(header string) time.Duration {
	if sec, err := strconv.ParseUint(header, 10, 63); err == nil {
		return time.Duration(min(sec, 86400)) * time.Second
	}
	if at, err := http.ParseTime(header); err == nil {
		return max(0, time.Until(at))
	}
	return time.Duration(min(max(p.Delay, 1), 86400)) * time.Second
}

// The first generation response can explicitly decline the request while object
// confirmation is pending. Replay the exact signed request only in that case
// or after an explicitly retryable rate limit.
func retryPendingMedia(c *gin.Context, info *relaycommon.RelayInfo, baseURL string, resp *http.Response) (*http.Response, error) {
	original := resp.Request
	if original == nil || original.URL == nil || original.GetBody == nil || original.Method != http.MethodPost ||
		original.URL.String() != baseURL+"/v1/videos" || original.Header.Get("Idempotency-Key") != info.PublicTaskID || info.PublicTaskID == "" {
		return resp, nil
	}
	client, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return resp, nil
	}
	sender := *client
	sender.Jar = nil
	sender.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	deadline := time.Now().Add(30 * time.Second)
	ctx := c.Request.Context()
	for range 2 {
		if resp.StatusCode != http.StatusConflict && resp.StatusCode != http.StatusTooManyRequests {
			break
		}
		const maxReply = 64 << 10
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
		resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		var response struct {
			Error directUploadProblem `json:"error"`
		}
		if readErr != nil || len(body) > maxReply || common.Unmarshal(body, &response) != nil ||
			response.Error.Retryable == nil || !*response.Error.Retryable || resp.StatusCode == http.StatusConflict && !response.Error.mediaPending() {
			break
		}
		delay := response.Error.retryDelay(resp.Header.Get("Retry-After"))
		if time.Now().Add(delay).After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return resp, nil
		case <-time.After(delay):
		}
		if ctx.Err() != nil {
			break
		}
		req := original.Clone(ctx)
		req.Body, err = original.GetBody()
		if err != nil {
			break
		}
		resp.Body.Close()
		resp, err = sender.Do(req)
		if err != nil {
			return nil, err
		}
		if id := resp.Header.Get(common.RequestIdKey); id != "" {
			c.Set(common.UpstreamRequestIdKey, id)
		}
	}
	return resp, nil
}

type directUpload struct {
	platform http.Client
	baseURL  string
	apiKey   string
	uploadID string
	mediaID  string
}

func directUploadError(stage, reason string, status, attempt int) *videoReferenceError {
	message := "reference upload failed during " + stage
	localStatus := http.StatusBadGateway
	if status != 0 {
		message += fmt.Sprintf(" (HTTP %d)", status)
		if status/100 == 4 && status != http.StatusTooManyRequests {
			localStatus = http.StatusBadRequest
		}
	}
	return &videoReferenceError{message: message, status: localStatus, reason: reason, upstreamStatus: status, attempt: attempt, noRetry: true}
}

func uploadDirectReference(ctx context.Context, info *relaycommon.RelayInfo, baseURL, filename, mimeType string, data []byte) (id string, err error) {
	// Only the operator's HTTPS channel endpoint may receive the platform key.
	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || strings.ContainsAny(baseURL, "?#") {
		return "", directUploadError("upload setup", "invalid_request", 0, 1)
	}
	client, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil || info.TaskRelayInfo == nil || info.PublicTaskID == "" {
		return "", directUploadError("upload setup", "invalid_request", 0, 1)
	}
	u := directUpload{platform: *client, baseURL: base.String(), apiKey: info.ApiKey}
	u.platform.Jar = nil
	u.platform.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	body, err := common.Marshal(map[string]any{
		"filename": filename, "size_bytes": len(data), "mime_type": mimeType, "confirmation_mode": "object", "purpose": "media",
	})
	if err != nil {
		return "", err
	}
	// Bind each application to the task, the exact declaration and the bytes.
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00", info.PublicTaskID, body)
	hash.Write(data)
	session, err := u.session(ctx, "application", "", body, fmt.Sprintf("upload-%x", hash.Sum(nil)))
	if err != nil {
		return "", err
	}
	u.uploadID, u.mediaID = session.UploadID, session.MediaID
	defer func() {
		if err != nil {
			logger.LogWarn(ctx, "video reference direct upload stopped: channel_id=%d upload_id=%s media_id=%s error=%v", info.ChannelId, u.uploadID, u.mediaID, err)
		}
	}()
	switch session.State {
	case "ready":
		return u.mediaID, nil
	case "sealed", "validating":
		return u.complete(ctx)
	case "authorized":
	default:
		return "", directUploadError("application", "invalid_response", 0, 1)
	}

	multipart := session.Mode == "multipart"
	partSize, count := len(data), 1
	switch session.Mode {
	case "single":
	case "multipart":
		partSize, count = session.PartSize, session.PartCount
		if partSize <= 0 || count > 10000 || count != 1+(len(data)-1)/partSize {
			return "", directUploadError("part layout", "invalid_response", 0, 1)
		}
	default:
		return "", directUploadError("upload mode", "invalid_response", 0, 1)
	}
	for i := range count {
		offset := i * partSize
		part := data[offset : offset+min(partSize, len(data)-offset)]
		auth := session.Authorization
		if multipart || auth.ExpiresAt <= time.Now().Unix() {
			path := "/authorization"
			if multipart {
				path = fmt.Sprintf("/parts/%d/authorization", i+1)
			}
			signed, err := u.session(ctx, "authorization", path, []byte("{}"), "")
			if err != nil {
				return "", err
			}
			if signed.State != "authorized" {
				return "", directUploadError("authorization", "invalid_response", 0, 1)
			}
			auth = signed.Authorization
		}
		if putErr := auth.put(ctx, part); putErr != nil {
			// A lost acknowledgement can mean object storage already has the bytes.
			if ctx.Err() == nil && (putErr.reason == "transport" || putErr.reason == "timeout" || putErr.upstreamStatus >= 500) {
				observed, err := u.session(ctx, "status", "", nil, "")
				if err == nil {
					switch observed.State {
					case "ready":
						return u.mediaID, nil
					case "sealed", "validating":
						return u.complete(ctx)
					case "authorized":
						if i+1 == count {
							return u.complete(ctx)
						}
					}
				}
			}
			return "", putErr
		}
	}
	if multipart {
		return u.complete(ctx)
	}
	return u.mediaID, nil
}

func (u *directUpload) complete(ctx context.Context) (string, error) {
	s, err := u.session(ctx, "confirmation", "/complete", []byte("{}"), "")
	if err != nil {
		return "", err
	}
	if s.State != "ready" {
		return "", directUploadError("confirmation", "invalid_response", http.StatusOK, 1)
	}
	return s.MediaID, nil
}

// session sends credentials only to the configured channel endpoint. Every retry
// repeats the same operation; only an application carries an idempotency key.
func (u *directUpload) session(ctx context.Context, stage, suffix string, body []byte, key string) (directUploadSession, error) {
	endpoint := u.baseURL + "/v3/media/uploads"
	if u.uploadID != "" {
		endpoint += "/" + u.uploadID
	}
	method, wantStatus := http.MethodPost, http.StatusOK
	recoverReply := key != "" || stage == "confirmation"
	if stage == "status" {
		method = http.MethodGet
	} else if stage == "application" {
		wantStatus = http.StatusCreated
	}
	failures := 0
	for attempt := 1; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, endpoint+suffix, bytes.NewReader(body))
		if err != nil {
			return directUploadSession{}, directUploadError(stage, "invalid_request", 0, attempt)
		}
		req.Header.Set("Authorization", "Bearer "+u.apiKey)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		resp, err := u.platform.Do(req)
		delay := time.Second
		var failure *videoReferenceError
		var retry, pending bool
		if err != nil {
			failure = directUploadError(stage, uploadTransportFailure(err), 0, attempt)
			retry = recoverReply
		} else {
			const maxReply = 1 << 20
			reply, readErr := io.ReadAll(io.LimitReader(resp.Body, maxReply+1))
			resp.Body.Close()
			var s directUploadSession
			validJSON := readErr == nil && len(reply) <= maxReply && common.Unmarshal(reply, &s) == nil
			status := resp.StatusCode
			if status == wantStatus || stage == "confirmation" && status == http.StatusAccepted {
				same := directUploadID.MatchString(s.UploadID) && videoMediaID.MatchString(s.MediaID) &&
					(u.uploadID == "" || s.UploadID == u.uploadID && s.MediaID == u.mediaID)
				if validJSON && same {
					if status == wantStatus {
						return s, nil
					}
					pending = (s.State == "authorized" || s.State == "validating" || s.State == "sealed") && (s.Error.Retryable == nil || *s.Error.Retryable)
					retry = pending
				} else {
					retry = recoverReply && !validJSON && len(reply) <= maxReply
				}
				failure = directUploadError(stage, "invalid_response", status, attempt)
			} else {
				failure = directUploadError(stage, "upstream_http", status, attempt)
				if validJSON && s.Error.Retryable != nil {
					retry = *s.Error.Retryable && (status == 429 || status == 503 || stage == "confirmation" && status == 409 && s.Error.mediaPending())
				} else {
					retry = recoverReply && (status == 502 || status == 504)
				}
			}
			delay = s.Error.retryDelay(resp.Header.Get("Retry-After"))
		}
		// A pending session with Retry-After: 0 must not spin until the deadline.
		if pending {
			delay = max(delay, time.Second)
			failures = 0
		} else {
			failures++
		}
		if !retry || failures >= 3 {
			return directUploadSession{}, failure
		}
		select {
		case <-ctx.Done():
			return directUploadSession{}, directUploadError(stage, uploadTransportFailure(ctx.Err()), 0, attempt)
		case <-time.After(delay):
		}
	}
}

func (a uploadAuthorization) put(ctx context.Context, data []byte) *videoReferenceError {
	target, err := url.Parse(a.URL)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || target.Fragment != "" ||
		a.Method != http.MethodPut || a.ContentLength != len(data) || a.ExpiresAt <= time.Now().Unix() {
		return directUploadError("storage authorization", "invalid_response", 0, 1)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, a.URL, bytes.NewReader(data))
	if err != nil {
		return directUploadError("storage authorization", "invalid_response", 0, 1)
	}
	req.GetBody = nil
	for k, v := range a.Headers {
		switch strings.ToLower(k) {
		case "host":
			if !strings.EqualFold(v, target.Host) {
				return directUploadError("storage authorization", "invalid_response", 0, 1)
			}
		case "content-length":
			if v != strconv.Itoa(len(data)) {
				return directUploadError("storage authorization", "invalid_response", 0, 1)
			}
		case "authorization", "proxy-authorization", "cookie", "transfer-encoding":
			return directUploadError("storage authorization", "invalid_response", 0, 1)
		default:
			req.Header.Set(k, v)
		}
	}
	client := *service.GetSSRFProtectedHTTPClient()
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		// net/http errors may include the signed URL.
		return directUploadError("storage transfer", uploadTransportFailure(err), 0, 1)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusCreated {
		return directUploadError("storage transfer", "upstream_http", resp.StatusCode, 1)
	}
	return nil
}
