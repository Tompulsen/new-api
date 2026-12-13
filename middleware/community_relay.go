package middleware

import (
	"crypto/hmac"
	"encoding/base64"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

const (
	communityReadSeconds = 3 * 24 * 3600
	// Allow for upload, the proxy queue deadline and five minutes of handoff time.
	communityImageSubmitSeconds = (15 + 60 + 5) * 60
	communityVideoSubmitSeconds = (10 + 120 + 5) * 60
)

var (
	communityRequestID  = regexp.MustCompile(`^[a-f0-9]{64}$`)
	communityGeminiPath = regexp.MustCompile(`^/v1beta/models/([A-Za-z0-9._-]{1,200}):(?:generateContent|streamGenerateContent\?alt=sse)$`)
	communityTaskPath   = regexp.MustCompile(`^/v1/(?:tasks/([A-Za-z0-9_-]{1,200})(?:/artifacts(?:/[A-Za-z0-9_-][A-Za-z0-9_.-]{0,199}/content)?)?|videos/([A-Za-z0-9_-]{1,200})(?:/content)?|images/generations\?task_id=([A-Za-z0-9_-]{1,200}))$`)
)

type communityTicket struct {
	User        int    `json:"u"`
	Version     int64  `json:"v"`
	Group       string `json:"g"`
	Model       string `json:"m"`
	Path        string `json:"p"`
	Request     string `json:"r"`
	Issued      int64  `json:"i"`
	NativeImage bool   `json:"n,omitempty"`
}

// Resolve only the translations performed by the community async workers.
func (t communityTicket) submission() (string, int64) {
	switch t.Path {
	case "/async-images/v1/tasks":
		return "/v1/images/generations", t.Issued + communityImageSubmitSeconds
	case "/async-images/v1/edits":
		return "/v1/images/edits", t.Issued + communityImageSubmitSeconds
	case "/async-videos/v1/tasks":
		return "/v1/videos", t.Issued + communityVideoSubmitSeconds
	case "/v1/images/generations", "/v1/images/edits":
		return t.Path, t.Issued + communityImageSubmitSeconds
	case "/v1/images/variations":
		return t.Path, t.Issued + 35*60
	case "/v1/chat/completions", "/v1/responses", "/v1/messages", "/v1/videos":
		return t.Path, t.Issued + 300
	default:
		if match := communityGeminiPath.FindStringSubmatch(t.Path); match != nil && match[1] == t.Model {
			if t.NativeImage && strings.HasSuffix(t.Path, ":generateContent") {
				return t.Path, t.Issued + communityImageSubmitSeconds
			}
			return t.Path, t.Issued + 35*60
		}
		return "", 0
	}
}

func (t communityTicket) allowsModel(userGroup string) bool {
	groups := []string{t.Group}
	if t.Group == "auto" && service.GroupInUserUsableGroups(userGroup, "auto") {
		groups = service.GetUserAutoGroup(userGroup)
	} else if !service.IsUserSelectableGroup(userGroup, t.Group) {
		return false
	}
	names := []string{t.Model}
	if normalized := ratio_setting.RoutingMatchModelName(t.Model); normalized != "" && normalized != t.Model {
		names = append(names, normalized)
	}
	var ability model.Ability
	result := model.DB.Select("model").Where(map[string]any{"group": groups, "model": names, "enabled": true}).Limit(1).Find(&ability)
	return result.Error == nil && result.RowsAffected == 1 && slices.Contains(names, ability.Model)
}

// Only this gateway issues capabilities. The community wallet proof key cannot mint one.
func communityTicketMAC(payload string) string {
	return common.GenerateHMACWithKey([]byte(common.CryptoSecret), "new-api/community-relay/ca1\x00"+os.Getenv("COMMUNITY_WALLET_CLIENT_ID")+"\x00"+payload)
}

func IssueCommunityRelay(c *gin.Context) {
	if os.Getenv("COMMUNITY_ACCOUNT_RELAY_ENABLED") != "true" || len(common.CryptoSecret) < 32 || common.CryptoSecret == os.Getenv("COMMUNITY_WALLET_SECRET") ||
		(os.Getenv("CRYPTO_SECRET") == "" && os.Getenv("SESSION_SECRET") == "") {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Service unavailable"})
		return
	}
	identity, ok := GetSessionAuthIdentity(c)
	requestID := c.GetHeader("Idempotency-Key")
	if !ok || c.GetBool("use_access_token") || c.GetInt(common.CommunityWalletUserKey) != identity.UserID ||
		!communityRequestID.MatchString(requestID) || c.ContentType() != gin.MIMEJSON {
		walletProofFailure(c)
		return
	}
	var input struct {
		Group, Model, Path string
		NativeImage        bool
	}
	if common.UnmarshalBodyReusable(c, &input) != nil || input.Model == "" || utf8.RuneCountInString(input.Model) > 255 || utf8.RuneCountInString(input.Group) > 128 {
		walletProofFailure(c)
		return
	}
	ticket := communityTicket{User: identity.UserID, Version: identity.UserAuthVersion, Group: input.Group, Model: input.Model,
		Path: input.Path, Request: requestID, Issued: time.Now().Unix(), NativeImage: input.NativeImage}
	if route, _ := ticket.submission(); route == "" || !ticket.allowsModel(c.GetString("user_group")) {
		walletProofFailure(c)
		return
	}
	raw, err := common.Marshal(ticket)
	payload := base64.RawURLEncoding.EncodeToString(raw)
	token := "ca1." + payload + "." + communityTicketMAC(payload)
	if err != nil {
		walletProofFailure(c)
		return
	}
	if len(token) > 512 {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"success": false, "code": "COMMUNITY_RELAY_TICKET_TOO_LONG", "message": "The model and group exceed the relay ticket size limit."})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"ticket": token, "userId": identity.UserID}})
}

func authenticateCommunityRelay(c *gin.Context, token string) {
	payload, mac, ok := strings.Cut(token, ".")
	if !ok || len(token) > 508 || len(common.CryptoSecret) < 32 || common.CryptoSecret == os.Getenv("COMMUNITY_WALLET_SECRET") ||
		!hmac.Equal([]byte(mac), []byte(communityTicketMAC(payload))) {
		walletProofFailure(c)
		return
	}
	now := time.Now().Unix()
	raw, err := base64.RawURLEncoding.Strict().DecodeString(payload)
	var ticket communityTicket
	if err != nil || common.Unmarshal(raw, &ticket) != nil || ticket.Issued > now || ticket.Issued+communityReadSeconds <= now {
		walletProofFailure(c)
		return
	}
	user, err := model.GetUserCache(ticket.User)
	if err != nil || user.Status != common.UserStatusEnabled || user.AuthVersion != ticket.Version {
		walletProofFailure(c)
		return
	}
	operation := model.WalletReference("community", os.Getenv("COMMUNITY_WALLET_CLIENT_ID"), strconv.Itoa(ticket.User), ticket.Request)
	path, until := ticket.submission()
	target := c.Request.URL.RequestURI()
	switch c.Request.Method {
	case http.MethodPost:
		if target != path || now >= until || c.GetInt(common.CommunityWalletUserKey) != ticket.User ||
			c.GetString(common.CommunityWalletOperationKey) != operation || !ticket.allowsModel(user.Group) {
			walletProofFailure(c)
			return
		}
		if !strings.HasPrefix(path, "/v1beta/models/") {
			req, err := getModelFromRequest(c)
			if err != nil || req.Model != ticket.Model {
				walletProofFailure(c)
				return
			}
		}
		// A fresh wallet proof may be sent after a lost reply. Claim the operation
		// across replicas before dispatch, including for zero-price models.
		claim := model.UnifiedWalletNonce{ID: model.WalletReference("community-submit", operation), ExpiresAt: now + communityReadSeconds}
		if model.DB.Create(&claim).Error != nil {
			walletProofFailure(c)
			return
		}
	case http.MethodGet, http.MethodHead:
		if target == "/v1/models" && c.Request.Method == http.MethodGet {
			c.Header("Cache-Control", "private, no-store")
			c.Header("X-Community-User", strconv.Itoa(ticket.User))
			c.Header("X-Community-Idempotency-Key", ticket.Request)
			c.Header("X-Community-Submit-Until", strconv.FormatInt(until, 10))
			c.AbortWithStatusJSON(http.StatusOK, gin.H{"object": "list", "data": []gin.H{{"id": ticket.Model, "object": "model"}}})
			return
		}
		match := communityTaskPath.FindStringSubmatch(target)
		if match == nil {
			walletProofFailure(c)
			return
		}
		task, exists, err := model.GetByTaskId(ticket.User, match[1]+match[2]+match[3])
		if err != nil || !exists || task.PrivateData.WalletOperationID != operation {
			walletProofFailure(c)
			return
		}
	default:
		walletProofFailure(c)
		return
	}
	user.WriteContext(c)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, ticket.Group)
	if err := SetupContextForToken(c, &model.Token{UserId: ticket.User, Name: "community", Group: ticket.Group, UnlimitedQuota: true}); err != nil {
		walletProofFailure(c)
		return
	}
	c.Next()
}
