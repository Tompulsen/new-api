package controller

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Server-side lottery access permits reward delivery and eligibility/summary
// reads. It does not authorize administrative wallet adjustments.
func CommunityLotteryCredit(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	secret := os.Getenv("COMMUNITY_LOTTERY_SECRET")
	origin := communitySSOOrigin()
	if len(secret) < 32 || origin == "" {
		communitySSOError(c, http.StatusServiceUnavailable, "lottery_disabled")
		return
	}
	want := sha256.Sum256([]byte("Bearer " + secret))
	got := sha256.Sum256([]byte(c.GetHeader("Authorization")))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		communitySSOError(c, http.StatusUnauthorized, "invalid_lottery_credential")
		return
	}
	if c.Request.Method == http.MethodGet {
		rewardKinds := []string{"balance"}
		quotaPerPoint, rateErr := model.UnifiedWalletQuotaPerPoint()
		if model.UnifiedWalletEnabled() && rateErr == nil {
			rewardKinds = append(rewardKinds, model.WalletCharity)
		}
		capabilities := gin.H{"ready": true, "client_id": origin, "reward_kinds": rewardKinds, "exact_points": true, "quota_per_usd": common.QuotaPerUnit}
		if rateErr == nil {
			capabilities["quota_per_point"] = quotaPerPoint
		}
		if c.Request.URL.RawQuery == "" {
			c.JSON(http.StatusOK, capabilities)
			return
		}
		query, err := url.ParseQuery(c.Request.URL.RawQuery)
		basis, ids := query.Get("basis"), query["user_id"]
		if err != nil || len(query["client_id"]) != 1 || query.Get("client_id") != origin ||
			len(query) != 2+len(query["basis"]) || len(query["basis"]) > 1 ||
			(len(query["basis"]) == 1 && basis != "support" && basis != "wallet" && basis != "wallets") ||
			len(ids) == 0 || len(ids) > model.CommunityWalletPageSize || (basis != "wallets" && len(ids) != 1) {
			communitySSOError(c, http.StatusBadRequest, "invalid_request")
			return
		}
		userIDs := make([]int, 0, len(ids))
		for _, raw := range ids {
			id, err := strconv.Atoi(raw)
			if err != nil || id <= 0 || id > common.MaxWalletQuota || strconv.Itoa(id) != raw || slices.Contains(userIDs, id) {
				communitySSOError(c, http.StatusBadRequest, "invalid_request")
				return
			}
			userIDs = append(userIDs, id)
		}
		if basis == "wallets" {
			results, err := model.GetCommunityWalletSummaries(c.Request.Context(), userIDs)
			if err != nil {
				communitySSOError(c, http.StatusServiceUnavailable, "wallet_summary_failed")
				return
			}
			c.JSON(http.StatusOK, gin.H{"ready": true, "client_id": origin, "basis": basis, "quota_per_point": quotaPerPoint, "wallets": results})
			return
		}
		userID := userIDs[0]
		if basis == "wallet" {
			result, err := model.GetCommunityWalletSummary(c.Request.Context(), userID)
			if err != nil {
				status := http.StatusServiceUnavailable
				if errors.Is(err, gorm.ErrRecordNotFound) {
					status = http.StatusBadRequest
				}
				communitySSOError(c, status, "wallet_summary_failed")
				return
			}
			c.JSON(http.StatusOK, gin.H{"ready": true, "client_id": origin, "user_id": userID, "basis": "wallet", "quota_per_point": quotaPerPoint, "wallet": result})
			return
		}
		if basis == "support" {
			result, err := model.GetCommunityLotterySupport(userID)
			if err != nil {
				status := http.StatusServiceUnavailable
				if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, model.ErrInvalidTopUpQuota) {
					status = http.StatusBadRequest
				}
				communitySSOError(c, status, "lottery_support_failed")
				return
			}
			capabilities["user_id"], capabilities["basis"] = userID, "support"
			capabilities["support_cny_fen"], capabilities["has_support"] = result.SupportCNYFen, result.HasSupport
			c.JSON(http.StatusOK, capabilities)
			return
		}
		consumption, err := model.GetCommunityLotteryConsumption(userID)
		if err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, model.ErrInvalidTopUpQuota) {
				status = http.StatusBadRequest
			}
			communitySSOError(c, status, "lottery_consumption_failed")
			return
		}
		capabilities["user_id"], capabilities["basis"] = userID, "consumption"
		capabilities["consumption_cny_fen"], capabilities["has_consumption"] = consumption.ConsumptionCNYFen, consumption.HasConsumption
		c.JSON(http.StatusOK, capabilities)
		return
	}
	var request struct {
		ClientID      string            `json:"client_id"`
		UserID        int               `json:"user_id"`
		Reference     string            `json:"reference"`
		Cents         int64             `json:"amount_cents"`
		RewardKind    common.RawMessage `json:"reward_kind"`
		ValidityHours common.RawMessage `json:"validity_hours"`
		Points        *int64            `json:"points"`
		WelfareScope  string            `json:"welfare_scope"`
		WelfarePeriod string            `json:"welfare_period"`
	}
	if !strings.HasPrefix(c.GetHeader("Content-Type"), "application/json") || common.DecodeJsonBody(c.Request.Body, &request) != nil || request.ClientID != origin {
		communitySSOError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	if (request.WelfareScope != "" || request.WelfarePeriod != "") && !model.ValidateWelfareScope(request.WelfareScope, request.WelfarePeriod) {
		communitySSOError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	var rewards []model.CommunityLotteryReward
	if strings.HasSuffix(c.Request.URL.Path, "/lottery/charity") || len(request.RewardKind) != 0 || len(request.ValidityHours) != 0 || request.Points != nil {
		var reward model.CommunityLotteryReward
		if len(request.RewardKind) == 0 || len(request.ValidityHours) == 0 ||
			common.Unmarshal(request.RewardKind, &reward.Kind) != nil ||
			common.Unmarshal(request.ValidityHours, &reward.ValidityHours) != nil ||
			reward.Kind != model.WalletCharity || reward.ValidityHours < 1 || reward.ValidityHours > 8760 {
			communitySSOError(c, http.StatusBadRequest, "invalid_request")
			return
		}
		if request.Points != nil {
			if *request.Points <= 0 || *request.Points > 1000000000 || request.Cents != 0 {
				communitySSOError(c, http.StatusBadRequest, "invalid_request")
				return
			}
			reward.Points = *request.Points
		}
		reward.WelfareScope, reward.WelfarePeriod = request.WelfareScope, request.WelfarePeriod
		rewards = append(rewards, reward)
	} else if request.WelfareScope != "" {
		rewards = append(rewards, model.CommunityLotteryReward{WelfareScope: request.WelfareScope, WelfarePeriod: request.WelfarePeriod})
	}
	receipt, replayed, err := model.CreditCommunityLottery(request.UserID, request.Reference, request.Cents, rewards...)
	if err != nil {
		if writeRegistrationAbuseError(c, err) {
			return
		}
		status := http.StatusServiceUnavailable
		if errors.Is(err, model.ErrLotteryCreditConflict) {
			status = http.StatusConflict
		}
		if errors.Is(err, model.ErrInvalidTopUpQuota) || errors.Is(err, model.ErrWalletQuotaLimitExceeded) || errors.Is(err, model.ErrTopUpQuotaLimitExceeded) || errors.Is(err, gorm.ErrRecordNotFound) {
			status = http.StatusBadRequest
		}
		communitySSOError(c, status, "lottery_credit_failed")
		return
	}
	var snapshot any
	if receipt.LotteryCredit != nil {
		fields := gin.H{"id": receipt.Id, "quota_added": receipt.LotteryCredit.QuotaAdded, "quota_per_usd": receipt.LotteryCredit.QuotaPerUSD}
		if receipt.LotteryCredit.RewardKind == model.WalletCharity {
			fields["reward_kind"], fields["validity_hours"] = receipt.LotteryCredit.RewardKind, receipt.LotteryCredit.ValidityHours
			fields["expires_at"], fields["credited_at"] = receipt.LotteryCredit.ExpiresAt, receipt.LotteryCredit.CreditedAt
			fields["points"], fields["lot_id"], fields["quota_per_point"] = receipt.LotteryCredit.Points, receipt.LotteryCredit.LotID, receipt.LotteryCredit.QuotaPerPoint
			if receipt.LotteryCredit.RequestedPoints > 0 {
				fields["requested_points"] = receipt.LotteryCredit.RequestedPoints
			}
		}
		snapshot = fields
	}
	c.JSON(http.StatusOK, gin.H{"credited": true, "reference": receipt.TradeNo, "user_id": receipt.UserId, "amount_cents": receipt.Amount, "replayed": replayed, "receipt": snapshot})
}

func CommunityWelfareAdjust(c *gin.Context) {
	communityWelfareRequest(c, false)
}

func CommunityWelfareReconcile(c *gin.Context) {
	communityWelfareRequest(c, true)
}

func dedicatedWelfareSecret(secret string) bool {
	if len(secret) < 32 || secret != strings.TrimSpace(secret) || secret == common.SessionSecret || secret == common.CryptoSecret {
		return false
	}
	for _, key := range []string{"COMMUNITY_LOTTERY_SECRET", "COMMUNITY_WALLET_SECRET", "QXCHAT_MIGRATION_SECRET",
		"QXCHAT_SESSION_SECRET", "QXCHAT_IDENTITY_SECRET", "SESSION_SECRET", "CRYPTO_SECRET"} {
		if secret == os.Getenv(key) {
			return false
		}
	}
	return true
}

func communityWelfareRequest(c *gin.Context, reconcile bool) {
	c.Header("Cache-Control", "no-store")
	secret, origin := os.Getenv("COMMUNITY_WELFARE_ADMIN_SECRET"), communitySSOOrigin()
	if !dedicatedWelfareSecret(secret) || origin == "" {
		communitySSOError(c, http.StatusServiceUnavailable, "welfare_adjust_disabled")
		return
	}
	want := sha256.Sum256([]byte("Bearer " + secret))
	got := sha256.Sum256([]byte(c.GetHeader("Authorization")))
	if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
		communitySSOError(c, http.StatusUnauthorized, "invalid_welfare_credential")
		return
	}
	var input struct {
		ClientID string `json:"client_id"`
		model.CommunityWelfareAdjustment
	}
	if c.Request.Method != http.MethodPost || c.Request.URL.RawQuery != "" || c.ContentType() != "application/json" ||
		common.DecodeJsonBody(http.MaxBytesReader(c.Writer, c.Request.Body, 4096), &input) != nil || input.ClientID != origin {
		communitySSOError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	process := model.AdjustCommunityWelfare
	if reconcile {
		process = model.ReconcileCommunityWelfare
	}
	replayed, err := process(c.Request.Context(), input.CommunityWelfareAdjustment)
	switch {
	case errors.Is(err, model.ErrWalletConflict), errors.Is(err, model.ErrWalletInsufficient):
		communitySSOError(c, http.StatusConflict, "welfare_adjust_conflict")
	case errors.Is(err, model.ErrInvalidTopUpQuota), errors.Is(err, model.ErrWalletQuotaLimitExceeded):
		communitySSOError(c, http.StatusBadRequest, "invalid_welfare_adjustment")
	case err != nil:
		communitySSOError(c, http.StatusServiceUnavailable, "welfare_adjust_unavailable")
	default:
		c.JSON(http.StatusOK, gin.H{"client_id": origin, "user_id": input.UserID, "actor_id": input.ActorID, "request_id": input.RequestID,
			"delta": input.Delta, "validity_days": input.ValidityDays, "version": input.Version, "reason_hash": input.ReasonHash, "replayed": replayed})
	}
}
