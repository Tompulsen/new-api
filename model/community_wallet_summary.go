package model

import (
	"context"
	"database/sql"
	"sync"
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

const CommunityWalletPageSize = 30

type CommunityMemberWallet struct {
	UserID int `json:"user_id"`
	CommunityWalletSummary
}

type communityWalletTotal struct {
	UserID int
	State  string
	Amount decimal.Decimal
}

type communityWalletNet struct {
	UserID int
	State  string
	Kind   string
	LotID  int64
	Amount decimal.Decimal
}

type communityWalletRead struct {
	user      User
	rate      int64
	lots      []UnifiedWalletLot
	totals    []communityWalletTotal
	net       []communityWalletNet
	shared    sharedWalletSnapshot
	sharedErr error
}

func GetCommunityWalletSummary(ctx context.Context, userID int) (*CommunityWalletSummary, error) {
	page, err := readCommunityWallets(ctx, []int{userID})
	if err != nil {
		return nil, err
	}
	data := page[userID]
	if data == nil {
		return nil, gorm.ErrRecordNotFound
	}
	data.shared, data.sharedErr = qxchatWalletBalance(DB.WithContext(ctx), userID)
	return data.summary()
}

// Omit disabled, missing and individually unavailable wallets rather than
// returning a misleading zero balance or failing the entire directory.
func GetCommunityWalletSummaries(ctx context.Context, userIDs []int) ([]CommunityMemberWallet, error) {
	page, err := readCommunityWallets(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	if QXChatSharedWalletEnabled() {
		if !common.QXChatSourceEnabled() {
			return nil, ErrWalletUnavailable
		}
		var identities []QXChatIdentity
		if err := DB.WithContext(ctx).Select("user_id", "state", "source_id", "authority_version").Where("user_id IN ?", userIDs).Find(&identities).Error; err != nil {
			return nil, err
		}
		// The external source only accepts a single linked identity. Bound
		// both concurrent calls and total waiting time, outside the SQL tx.
		sharedCtx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		defer cancel()
		slots := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, identity := range identities {
			data := page[identity.UserID]
			if data == nil {
				continue
			}
			if sharedCtx.Err() != nil {
				data.sharedErr = sharedCtx.Err()
				continue
			}
			slots <- struct{}{}
			wg.Go(func() {
				defer func() { <-slots }()
				data.shared, data.sharedErr = readQXChatBalance(sharedCtx, identity)
			})
		}
		wg.Wait()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := make([]CommunityMemberWallet, 0, len(page))
	for _, id := range userIDs {
		if data := page[id]; data != nil {
			summary, err := data.summary()
			if err == nil {
				result = append(result, CommunityMemberWallet{UserID: id, CommunityWalletSummary: *summary})
			}
		}
	}
	return result, nil
}

// Four set-based reads in one snapshot, without creating wallet rows or
// taking the settlement lock. A ledger entry must belong to the same user
// as its operation, including when both owners occur in the requested page.
func readCommunityWallets(ctx context.Context, userIDs []int) (map[int]*communityWalletRead, error) {
	if !UnifiedWalletEnabled() || len(userIDs) == 0 || len(userIDs) > CommunityWalletPageSize {
		return nil, ErrWalletUnavailable
	}
	rate, err := UnifiedWalletQuotaPerPoint()
	if err != nil {
		return nil, err
	}
	page := make(map[int]*communityWalletRead, len(userIDs))
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var users []User
		if err := tx.Select("id", "quota", "used_quota").Where("id IN ? AND status = ?", userIDs, common.UserStatusEnabled).Find(&users).Error; err != nil {
			return err
		}
		for _, user := range users {
			page[user.Id] = &communityWalletRead{user: user, rate: rate}
		}
		var lots []UnifiedWalletLot
		if err := tx.Select("id", "user_id", "kind", "source", "initial_points", "initial_quota", "remaining_quota", "expires_at").
			Where("user_id IN ? AND kind = ?", userIDs, WalletCharity).Order("id").Find(&lots).Error; err != nil {
			return err
		}
		for _, lot := range lots {
			if data := page[lot.UserID]; data != nil {
				data.lots = append(data.lots, lot)
			}
		}
		operations := tx.Model(&UnifiedWalletOperation{}).Where("user_id IN ? AND mode = ? AND state IN ?", userIDs, WalletCommunity, []string{"settled", "reserved"})
		var totals []communityWalletTotal
		if err := operations.Session(&gorm.Session{}).Select("user_id, state, SUM(quota) AS amount").Group("user_id, state").Scan(&totals).Error; err != nil {
			return err
		}
		for _, total := range totals {
			if data := page[total.UserID]; data != nil {
				data.totals = append(data.totals, total)
			}
		}
		var net []communityWalletNet
		if err := tx.Model(&UnifiedWalletEntry{}).Select("user_id, op.state, kind, lot_id, SUM(quota_delta) AS amount").
			Joins("JOIN (?) AS op ON op.id = operation_id AND op.owner_id = user_id", operations.Select("id, state, user_id AS owner_id")).
			Where("user_id IN ? AND event IN ?", userIDs, []string{"debit", "refund", "refund_reversal_debt"}).
			Group("user_id, op.state, kind, lot_id").Scan(&net).Error; err != nil {
			return err
		}
		for _, row := range net {
			if data := page[row.UserID]; data != nil {
				data.net = append(data.net, row)
			}
		}
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return page, err
}

func (data *communityWalletRead) summary() (*CommunityWalletSummary, error) {
	if data.sharedErr != nil {
		return nil, data.sharedErr
	}
	user, lots, rate := data.user, data.lots, data.rate
	var result CommunityWalletSummary
	view := UnifiedWalletView{TotalAPIQuota: int64(user.Quota)}
	now := time.Now().Unix()
	active := make([]UnifiedWalletLot, 0, len(lots))
	byID := make(map[int64]UnifiedWalletLot, len(lots))
	for _, lot := range lots {
		if lot.InitialQuota <= 0 || lot.InitialPoints < 0 || lot.RemainingQuota < 0 || lot.RemainingQuota > lot.InitialQuota {
			return nil, ErrWalletInvariant
		}
		byID[lot.ID] = lot
		if lot.RemainingQuota > 0 && (lot.ExpiresAt == 0 || lot.ExpiresAt > now) {
			active = append(active, lot)
		}
	}
	if err := fillWalletPoints(&view, active, rate); err != nil {
		return nil, err
	}
	result.AdjustablePoints, result.Version = communityAdjustable(active, rate)
	// Value reservations and spend at the original lot rate. Reversals
	// may refund paid funds as legacy credit.
	type usage struct {
		remaining, welfare, permanent decimal.Decimal
	}
	var settled, reserved usage
	for _, total := range data.totals {
		if total.State == "settled" {
			settled.remaining = total.Amount
		} else {
			reserved.remaining = total.Amount
		}
	}
	unit := decimal.NewFromInt(rate)
	for _, row := range data.net {
		bucket := &settled
		if row.State == "reserved" {
			bucket = &reserved
		}
		bucket.remaining = bucket.remaining.Add(row.Amount)
		switch row.Kind {
		case WalletCharity:
			lot, ok := byID[row.LotID]
			if !ok || row.Amount.IsPositive() {
				return nil, ErrWalletInvariant
			}
			bucket.welfare = bucket.welfare.Sub(row.Amount.Mul(decimal.NewFromInt(lot.InitialPoints)).Div(decimal.NewFromInt(lot.InitialQuota)))
		case WalletQXChat:
			bucket.welfare = bucket.welfare.Sub(row.Amount.Div(unit))
		case WalletLegacy, WalletPaid:
			bucket.permanent = bucket.permanent.Sub(row.Amount)
		default:
			return nil, ErrWalletInvariant
		}
	}
	for _, bucket := range []usage{settled, reserved} {
		if !bucket.remaining.IsZero() || bucket.welfare.IsNegative() || bucket.permanent.IsNegative() {
			return nil, ErrWalletInvariant
		}
	}
	result.CharitySpent = settled.welfare.Truncate(6).String()
	result.PermanentSpent = settled.permanent.Div(unit).Truncate(6).String()
	result.ReservedPoints = reserved.welfare.Add(reserved.permanent.Div(unit)).Truncate(6).String()
	result.GatewayUsedPoints = decimal.NewFromInt(int64(max(user.UsedQuota, 0))).Div(unit).Truncate(6).String()
	if err := mergeSharedWalletPoints(&view, data.shared); err != nil {
		return nil, err
	}
	result.CharityPoints, result.PermanentPoints = view.CharityPoints, view.PermanentPoints
	result.CharityExpiringAt, result.CharityExpiringPoints = view.CharityExpiringAt, view.CharityExpiringPoints
	return &result, nil
}
