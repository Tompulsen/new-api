package model

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const walletCommunityAdmin = "community_admin"

var (
	communityAdjustmentID   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	communityAdjustmentHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type CommunityWelfareAdjustment struct {
	UserID       int    `json:"user_id"`
	ActorID      int    `json:"actor_id"`
	RequestID    string `json:"request_id"`
	Delta        int64  `json:"delta"`
	ValidityDays int    `json:"validity_days"`
	Version      string `json:"version"`
	ReasonHash   string `json:"reason_hash"`
}

func adjustableCommunityLot(lot UnifiedWalletLot, rate int64) bool {
	return lot.Kind == WalletCharity && (lot.Source == "community_lottery" || lot.Source == walletCommunityAdmin) &&
		lot.RemainingQuota > 0 && lot.RemainingQuota <= lot.InitialQuota && rate > 0 &&
		lot.InitialQuota%rate == 0 && lot.InitialQuota/rate == lot.InitialPoints
}

// Both the summary and the locked write pass active lots ordered by ID.
func communityAdjustable(lots []UnifiedWalletLot, rate int64) (points string, version string) {
	if rate <= 0 {
		return "", ""
	}
	parts := []string{walletCommunityAdmin, strconv.FormatInt(rate, 10)}
	quota := decimal.Zero
	for _, lot := range lots {
		if adjustableCommunityLot(lot, rate) {
			parts = append(parts, fmt.Sprintf("%d:%d:%d", lot.ID, lot.RemainingQuota, lot.ExpiresAt))
			quota = quota.Add(decimal.NewFromInt(lot.RemainingQuota))
		}
	}
	amount, _ := quota.QuoRem(decimal.NewFromInt(rate), 6)
	return amount.String(), WalletReference(parts...)
}

func AdjustCommunityWelfare(ctx context.Context, input CommunityWelfareAdjustment) (replayed bool, err error) {
	return recordCommunityWelfare(ctx, input, false)
}

// ReconcileCommunityWelfare confirms an existing credit/debit or closes the
// request permanently. It never opens a wallet, even for an active recipient.
func ReconcileCommunityWelfare(ctx context.Context, input CommunityWelfareAdjustment) (replayed bool, err error) {
	return recordCommunityWelfare(ctx, input, true)
}

func recordCommunityWelfare(ctx context.Context, input CommunityWelfareAdjustment, reconcile bool) (bool, error) {
	if input.UserID <= 0 || input.UserID > common.MaxWalletQuota || input.ActorID <= 0 || input.ActorID > common.MaxWalletQuota ||
		input.UserID == input.ActorID || input.Delta == 0 || input.Delta < -1_000_000 || input.Delta > 1_000_000 ||
		(input.Delta > 0 && (input.ValidityDays < 1 || input.ValidityDays > 365)) || (input.Delta < 0 && input.ValidityDays != 0) ||
		!communityAdjustmentID.MatchString(input.RequestID) || !communityAdjustmentHash.MatchString(input.Version) || !communityAdjustmentHash.MatchString(input.ReasonHash) {
		return false, ErrInvalidTopUpQuota
	}
	body, err := common.Marshal(input)
	if err != nil {
		return false, err
	}
	// A request ID is global, while its digest binds the actor, target, reason and exact adjustment.
	id := WalletReference(walletCommunityAdmin, input.RequestID)
	digest := WalletReference(walletCommunityAdmin, string(body))
	db := DB.WithContext(ctx)
	now := common.GetTimestamp()
	op := UnifiedWalletOperation{
		ID: id, UserID: input.UserID, Mode: walletCommunityAdmin, State: "rejected",
		Allocations: []WalletAllocation{{Reference: digest, Kind: WalletCharity}},
		CreatedAt:   now, UpdatedAt: now,
	}
	var rejected error
	var insertFailed bool
	err = db.Transaction(func(tx *gorm.DB) error {
		// Claim the ID before any wallet work. A competing reconcile or adjust
		// must wait for this transaction's terminal receipt or its rollback.
		if err := tx.Create(&op).Error; err != nil {
			insertFailed = true
			return err
		}
		if reconcile {
			rejected = ErrWalletConflict
			return nil
		}
		if !UnifiedWalletEnabled() {
			return ErrWalletUnavailable
		}
		// A business rejection must retain its receipt but discard all wallet
		// effects, including a lazily created account or a partial deduction.
		if err := tx.SavePoint("before_welfare").Error; err != nil {
			return err
		}
		err := applyCommunityWelfare(tx, input, &op)
		switch {
		case errors.Is(err, ErrInvalidTopUpQuota), errors.Is(err, ErrWalletQuotaLimitExceeded),
			errors.Is(err, ErrWalletConflict), errors.Is(err, ErrWalletInsufficient):
			rejected = err
			return tx.RollbackTo("before_welfare").Error
		case err != nil:
			return err
		}
		op.State = "adjusted"
		result := tx.Model(&op).Select("state", "quota", "allocations").Updates(&op)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrWalletInvariant
		}
		return nil
	})
	if insertFailed {
		// Read after rollback: PostgreSQL aborts the failed insert transaction,
		// and a racing success must never be mistaken for a rejection.
		var existing UnifiedWalletOperation
		if readErr := db.First(&existing, "id = ?", id).Error; readErr != nil {
			return false, err
		}
		if existing.UserID == input.UserID && existing.Mode == walletCommunityAdmin && existing.State == "adjusted" &&
			len(existing.Allocations) == 1 && existing.Allocations[0].Reference == digest {
			return true, nil
		}
		return false, ErrWalletConflict
	}
	if err != nil {
		return false, err
	}
	return false, rejected
}

func applyCommunityWelfare(tx *gorm.DB, input CommunityWelfareAdjustment, op *UnifiedWalletOperation) error {
	user, _, err := lockUnifiedWallet(tx, input.UserID)
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && user.Status != common.UserStatusEnabled) {
		return ErrInvalidTopUpQuota
	}
	if err != nil {
		return err
	}
	id := op.ID
	var actor User
	if err := tx.Select("id").Where("id = ? AND status = ?", input.ActorID, common.UserStatusEnabled).First(&actor).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrInvalidTopUpQuota
		}
		return err
	}
	rate, err := UnifiedWalletQuotaPerPoint()
	if err != nil {
		return err
	}
	quota, err := common.WalletQuotaFromDecimalStrict(decimal.NewFromInt(input.Delta).Abs().Mul(decimal.NewFromInt(rate)))
	if err != nil || quota <= 0 {
		return ErrInvalidTopUpQuota
	}
	now := common.GetTimestamp()
	var lots []UnifiedWalletLot
	if err := lockForUpdate(tx).Where("user_id = ? AND kind = ? AND remaining_quota > 0 AND (expires_at = 0 OR expires_at > ?)",
		input.UserID, WalletCharity, now).Order("id").Find(&lots).Error; err != nil {
		return err
	}
	if _, version := communityAdjustable(lots, rate); version != input.Version {
		return ErrWalletConflict
	}
	// This receipt is terminal and separate from usage settlement. Entries hold the
	// signed changes per lot, so the receipt stays bounded for large deductions.
	amount := int64(quota)
	op.Quota, op.Allocations[0].Quota = amount, amount
	if input.Delta > 0 {
		duration := int64(input.ValidityDays) * 86400
		if now <= 0 || now > common.MaxWalletQuota-duration {
			return ErrInvalidTopUpQuota
		}
		remaining := int64(common.MaxWalletQuota) - amount
		for _, lot := range lots {
			if lot.RemainingQuota > remaining {
				return ErrWalletQuotaLimitExceeded
			}
			remaining -= lot.RemainingQuota
		}
		lot := UnifiedWalletLot{
			UserID: input.UserID, Kind: WalletCharity, Reference: id, Source: walletCommunityAdmin,
			InitialPoints: input.Delta, InitialQuota: amount, RemainingQuota: amount, CreatedAt: now, ExpiresAt: now + duration,
		}
		if err := tx.Create(&lot).Error; err != nil {
			return err
		}
		if lot.ID <= 0 || lot.ID > common.MaxWalletQuota {
			return ErrWalletQuotaLimitExceeded
		}
		return walletEntry(tx, input.UserID, id, WalletAllocation{Kind: WalletCharity, LotID: lot.ID}, "admin_grant", amount)
	}

	// Preserve ID order for ties and spend non-expiring lots last.
	slices.SortStableFunc(lots, func(a, b UnifiedWalletLot) int {
		if a.ExpiresAt == 0 || b.ExpiresAt == 0 {
			return cmp.Compare(b.ExpiresAt, a.ExpiresAt)
		}
		return cmp.Compare(a.ExpiresAt, b.ExpiresAt)
	})
	for i := range lots {
		lot := &lots[i]
		if !adjustableCommunityLot(*lot, rate) {
			continue
		}
		take := min(amount, lot.RemainingQuota)
		if err := tx.Model(lot).Update("remaining_quota", lot.RemainingQuota-take).Error; err != nil {
			return err
		}
		if err := walletEntry(tx, input.UserID, id, WalletAllocation{Kind: WalletCharity, LotID: lot.ID}, "admin_deduct", -take); err != nil {
			return err
		}
		amount -= take
		if amount == 0 {
			return nil
		}
	}
	return ErrWalletInsufficient
}
