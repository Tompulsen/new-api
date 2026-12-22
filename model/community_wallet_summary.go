package model

import (
	"context"
	"database/sql"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type CommunityWalletSummary struct {
	CharityPoints         string  `json:"charity_points"`
	PermanentPoints       string  `json:"permanent_points"`
	CharityExpiringAt     *int64  `json:"charity_expiring_at"`
	CharityExpiringPoints *string `json:"charity_expiring_points"`
	CharitySpent          string  `json:"charity_spent"`
	PermanentSpent        string  `json:"permanent_spent"`
	ReservedPoints        string  `json:"reserved_points"`
	GatewayUsedPoints     string  `json:"gateway_used_points"`
	AdjustablePoints      string  `json:"adjustable_points"`
	Version               string  `json:"version"`
}

// The admin read must not lazily create a wallet or take the settlement lock.
func GetCommunityWalletSummary(ctx context.Context, userID int) (*CommunityWalletSummary, error) {
	if !UnifiedWalletEnabled() {
		return nil, ErrWalletUnavailable
	}
	rate, err := UnifiedWalletQuotaPerPoint()
	if err != nil {
		return nil, err
	}
	db := DB.WithContext(ctx)
	var result CommunityWalletSummary
	var view UnifiedWalletView
	err = db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.Select("id", "quota", "used_quota").Where("id = ? AND status = ?", userID, common.UserStatusEnabled).First(&user).Error; err != nil {
			return err
		}
		view.TotalAPIQuota = int64(user.Quota)
		var lots []UnifiedWalletLot
		if err := tx.Select("id", "kind", "source", "initial_points", "initial_quota", "remaining_quota", "expires_at").
			Where("user_id = ? AND kind = ?", userID, WalletCharity).Order("id").Find(&lots).Error; err != nil {
			return err
		}
		now := time.Now().Unix()
		active := make([]UnifiedWalletLot, 0, len(lots))
		byID := make(map[int64]UnifiedWalletLot, len(lots))
		for _, lot := range lots {
			if lot.InitialQuota <= 0 || lot.InitialPoints < 0 || lot.RemainingQuota < 0 || lot.RemainingQuota > lot.InitialQuota {
				return ErrWalletInvariant
			}
			byID[lot.ID] = lot
			if lot.RemainingQuota > 0 && (lot.ExpiresAt == 0 || lot.ExpiresAt > now) {
				active = append(active, lot)
			}
		}
		if err := fillWalletPoints(&view, active, rate); err != nil {
			return err
		}
		result.AdjustablePoints, result.Version = communityAdjustable(active, rate)
		// Keep reservations separate from spend, but value both at the original
		// charity lot rate. Reversals may refund paid funds as legacy credit.
		operations := tx.Model(&UnifiedWalletOperation{}).Where("user_id = ? AND mode = ? AND state IN ?",
			userID, WalletCommunity, []string{"settled", "reserved"})
		var totals []struct {
			State  string
			Amount decimal.Decimal
		}
		if err := operations.Session(&gorm.Session{}).Select("state, SUM(quota) AS amount").
			Group("state").Scan(&totals).Error; err != nil {
			return err
		}
		type usage struct {
			remaining, welfare, permanent decimal.Decimal
		}
		var settled, reserved usage
		for _, total := range totals {
			if total.State == "settled" {
				settled.remaining = total.Amount
			} else {
				reserved.remaining = total.Amount
			}
		}
		var net []struct {
			State  string
			Kind   string
			LotID  int64
			Amount decimal.Decimal
		}
		if err := tx.Model(&UnifiedWalletEntry{}).Select("op.state, kind, lot_id, SUM(quota_delta) AS amount").
			Joins("JOIN (?) AS op ON op.id = operation_id", operations.Select("id, state")).
			Where("user_id = ? AND event IN ?", userID, []string{"debit", "refund", "refund_reversal_debt"}).
			Group("op.state, kind, lot_id").Scan(&net).Error; err != nil {
			return err
		}
		unit := decimal.NewFromInt(rate)
		for _, row := range net {
			bucket := &settled
			if row.State == "reserved" {
				bucket = &reserved
			}
			bucket.remaining = bucket.remaining.Add(row.Amount)
			switch row.Kind {
			case WalletCharity:
				lot, ok := byID[row.LotID]
				if !ok || row.Amount.IsPositive() {
					return ErrWalletInvariant
				}
				bucket.welfare = bucket.welfare.Sub(row.Amount.Mul(decimal.NewFromInt(lot.InitialPoints)).Div(decimal.NewFromInt(lot.InitialQuota)))
			case WalletQXChat:
				bucket.welfare = bucket.welfare.Sub(row.Amount.Div(unit))
			case WalletLegacy, WalletPaid:
				bucket.permanent = bucket.permanent.Sub(row.Amount)
			default:
				return ErrWalletInvariant
			}
		}
		for _, bucket := range []usage{settled, reserved} {
			if !bucket.remaining.IsZero() || bucket.welfare.IsNegative() || bucket.permanent.IsNegative() {
				return ErrWalletInvariant
			}
		}
		result.CharitySpent = settled.welfare.Truncate(6).String()
		result.PermanentSpent = settled.permanent.Div(unit).Truncate(6).String()
		result.ReservedPoints = reserved.welfare.Add(reserved.permanent.Div(unit)).Truncate(6).String()
		result.GatewayUsedPoints = decimal.NewFromInt(int64(max(user.UsedQuota, 0))).Div(unit).Truncate(6).String()
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	if err := addSharedWalletPoints(db, userID, &view); err != nil {
		return nil, err
	}
	result.CharityPoints, result.PermanentPoints = view.CharityPoints, view.PermanentPoints
	result.CharityExpiringAt, result.CharityExpiringPoints = view.CharityExpiringAt, view.CharityExpiringPoints
	return &result, nil
}
