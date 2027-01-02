package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const (
	WalletAPI       = "api"
	WalletCommunity = "community"
	WalletLegacy    = "legacy"
	WalletPaid      = "paid"
	WalletCharity   = "charity"
	WalletQXChat    = "qxchat"
)

var (
	ErrWalletUnavailable  = errors.New("unified wallet is unavailable")
	ErrWalletInsufficient = errors.New("wallet quota insufficient")
	ErrWalletConflict     = errors.New("wallet operation conflicts with its original request")
	ErrWalletDuplicate    = errors.New("wallet request was already accepted; check its original result")
	ErrWalletInvariant    = errors.New("wallet source balances do not match the account balance")
)

// The flag is deliberately independent of UI settings. Enabling requires a drained
// legacy writer fleet; disabling after activation must not restore legacy writers.
func UnifiedWalletEnabled() bool { return os.Getenv("UNIFIED_WALLET_ENABLED") == "true" }

func UnifiedWalletQuotaPerPoint() (int64, error) {
	rate, err := strconv.ParseInt(os.Getenv("UNIFIED_WALLET_QUOTA_PER_CNY"), 10, 64)
	if err != nil || rate <= 0 || rate > int64(common.MaxWalletQuota) || rate%5000 != 0 {
		return 0, ErrWalletUnavailable
	}
	return rate / 5000, nil
}

type UnifiedWalletAccount struct {
	UserID      int   `gorm:"primaryKey;autoIncrement:false"`
	LegacyQuota int64 `gorm:"type:bigint;not null"`
	PaidQuota   int64 `gorm:"type:bigint;not null"`
	CreatedAt   int64 `gorm:"type:bigint;not null"`
}

type UnifiedWalletLot struct {
	ID             int64  `gorm:"primaryKey;autoIncrement"`
	UserID         int    `gorm:"index:idx_wallet_lot_owner,priority:1;not null"`
	Kind           string `gorm:"type:varchar(16);index:idx_wallet_lot_owner,priority:2;not null"`
	Reference      string `gorm:"type:varchar(64);uniqueIndex;not null"`
	Source         string `gorm:"type:varchar(64);not null"`
	InitialQuota   int64  `gorm:"type:bigint;not null"`
	RemainingQuota int64  `gorm:"type:bigint;not null"`
	ReversedQuota  int64  `gorm:"type:bigint;not null"`
	InitialPoints  int64  `gorm:"type:bigint;not null"`
	ExpiresAt      int64  `gorm:"type:bigint;not null"`
	CreatedAt      int64  `gorm:"type:bigint;not null"`
}

type WalletAllocation struct {
	Reference string `json:"reference,omitempty"`
	LotID     int64  `json:"lot_id"`
	Kind      string `json:"kind"`
	Quota     int64  `json:"quota"`
}

type UnifiedWalletOperation struct {
	ID           string             `gorm:"type:varchar(64);primaryKey"`
	UserID       int                `gorm:"index;not null"`
	Mode         string             `gorm:"type:varchar(16);not null"`
	State        string             `gorm:"type:varchar(16);not null"`
	Quota        int64              `gorm:"type:bigint;not null"`
	TokenID      int                `gorm:"not null"`
	TaskID       int64              `gorm:"type:bigint;index;not null"`
	MidjourneyID int                `gorm:"index;not null"`
	Allocations  []WalletAllocation `gorm:"serializer:json;type:text"`
	CreatedAt    int64              `gorm:"type:bigint;not null"`
	UpdatedAt    int64              `gorm:"type:bigint;not null"`
}

type UnifiedWalletEntry struct {
	ID          int64  `gorm:"primaryKey;autoIncrement"`
	UserID      int    `gorm:"index;not null"`
	OperationID string `gorm:"type:varchar(64);index;not null"`
	LotID       int64  `gorm:"index;not null"`
	Kind        string `gorm:"type:varchar(16);not null"`
	Event       string `gorm:"type:varchar(32);not null"`
	QuotaDelta  int64  `gorm:"type:bigint;not null"`
	CreatedAt   int64  `gorm:"type:bigint;not null"`
}

type UnifiedWalletNonce struct {
	ID        string `gorm:"type:varchar(64);primaryKey"`
	ExpiresAt int64  `gorm:"type:bigint;index;not null"`
}

type WalletImportLot struct {
	SourceLotID string `json:"source_lot_id"`
	Points      int64  `json:"points"`
	ExpiresAt   *int64 `json:"expires_at"`
}

type WalletImportRequest struct {
	TransferID     string            `json:"transfer_id"`
	SourceUserID   string            `json:"source_user_id"`
	NewAPIUserID   int               `json:"newapi_user_id"`
	BindingVersion int64             `json:"binding_version"`
	Lots           []WalletImportLot `json:"lots"`
}

type UnifiedWalletReceipt struct {
	TransferID     string `json:"transfer_id" gorm:"type:varchar(96);primaryKey"`
	SourceUserID   string `json:"-" gorm:"type:varchar(64);not null"`
	UserID         int    `json:"newapi_user_id" gorm:"index;not null"`
	BindingVersion int64  `json:"-" gorm:"type:bigint;not null"`
	Status         string `json:"status" gorm:"type:varchar(16);not null"`
	Points         int64  `json:"points" gorm:"type:bigint;not null"`
	ExpiredPoints  int64  `json:"expired_points" gorm:"type:bigint;not null"`
	Digest         string `json:"digest" gorm:"type:varchar(64);not null"`
	CreatedAt      int64  `json:"created_at" gorm:"type:bigint;not null"`
}

type UnifiedWalletView struct {
	Enabled                 bool    `json:"enabled"`
	Currency                string  `json:"currency"`
	PointsPerCNY            int     `json:"points_per_cny"`
	CharityPoints           string  `json:"charity_points"`
	PermanentPoints         string  `json:"permanent_points"`
	LegacyAPIQuota          int64   `json:"legacy_api_quota"`
	PaidAPIQuota            int64   `json:"paid_api_quota"`
	TotalAPIQuota           int64   `json:"total_api_quota"`
	CharityExpiringAt       *int64  `json:"charity_expiring_at"`
	CharityExpiringPoints   *string `json:"charity_expiring_points"`
	CharityDetailsAvailable bool    `json:"charity_details_available"`
}

type UnifiedWalletLotView struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Points    string `json:"points"`
	ExpiresAt *int64 `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
}

type UnifiedWalletLotsView struct {
	Items        []UnifiedWalletLotView `json:"items"`
	NextCursor   *string                `json:"next_cursor"`
	SharedPoints string                 `json:"shared_points"`
}

func MigrateUnifiedWallet(db *gorm.DB) error {
	if err := db.AutoMigrate(&UnifiedWalletAccount{}, &UnifiedWalletLot{}, &UnifiedWalletOperation{}, &UnifiedWalletEntry{}, &UnifiedWalletNonce{}, &UnifiedWalletReceipt{}, &UnifiedWalletPaymentReceipt{}, &UnifiedWalletPaymentReversal{}); err != nil {
		return err
	}
	if UnifiedWalletEnabled() {
		_, err := UnifiedWalletQuotaPerPoint()
		return err
	}
	var accounts int64
	if err := db.Model(&UnifiedWalletAccount{}).Limit(1).Count(&accounts).Error; err != nil {
		return err
	}
	if accounts > 0 {
		return errors.New("unified wallet has been activated; keep UNIFIED_WALLET_ENABLED=true to prevent unclassified writes")
	}
	return nil
}

func WalletReference(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		fmt.Fprintf(h, "%d:%s", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Lock the existing user row first, including during lazy classification. This
// serializes new accounts and all payment, API, community and import writers.
func lockUnifiedWallet(tx *gorm.DB, userID int) (*User, *UnifiedWalletAccount, error) {
	var user User
	if err := lockWalletUser(tx, userID, &user); err != nil {
		return nil, nil, err
	}
	var account UnifiedWalletAccount
	err := lockForUpdate(tx).First(&account, "user_id = ?", userID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		account = UnifiedWalletAccount{UserID: userID, LegacyQuota: int64(user.Quota), CreatedAt: time.Now().Unix()}
		err = tx.Create(&account).Error
	}
	if err != nil {
		return nil, nil, err
	}
	if account.PaidQuota < 0 || account.LegacyQuota+account.PaidQuota != int64(user.Quota) {
		return nil, nil, ErrWalletInvariant
	}
	return &user, &account, nil
}

func saveUnifiedWallet(tx *gorm.DB, user *User, account *UnifiedWalletAccount) error {
	total := account.LegacyQuota + account.PaidQuota
	if account.PaidQuota < 0 || total < -int64(common.MaxWalletQuota) || total > int64(common.MaxWalletQuota) {
		return ErrWalletQuotaLimitExceeded
	}
	if err := tx.Save(account).Error; err != nil {
		return err
	}
	return tx.Model(user).Update("quota", total).Error
}

func walletEntry(tx *gorm.DB, userID int, operation string, allocation WalletAllocation, event string, delta int64) error {
	return tx.Create(&UnifiedWalletEntry{UserID: userID, OperationID: operation, LotID: allocation.LotID, Kind: allocation.Kind, Event: event, QuotaDelta: delta, CreatedAt: time.Now().Unix()}).Error
}

func takeWalletQuota(tx *gorm.DB, account *UnifiedWalletAccount, operation, mode string, amount int64, requireAvailable bool) ([]WalletAllocation, error) {
	allocations := []WalletAllocation{}
	remaining := amount
	if mode == WalletAPI && account.LegacyQuota > 0 {
		take := min(remaining, account.LegacyQuota)
		account.LegacyQuota -= take
		remaining -= take
		allocations = append(allocations, WalletAllocation{Kind: WalletLegacy, Quota: take})
	}
	kinds := []string{WalletPaid}
	if mode == WalletCommunity {
		kinds = []string{WalletCharity, WalletQXChat, WalletPaid}
	} else if mode == qxLocalMode {
		kinds = []string{WalletCharity, WalletPaid}
	}
	for _, kind := range kinds {
		if remaining == 0 {
			break
		}
		if kind == WalletQXChat {
			allocation, err := reserveQXChatWallet(tx, account.UserID, operation, remaining)
			if err != nil {
				return nil, err
			}
			if allocation.Quota > 0 {
				allocations = append(allocations, allocation)
				remaining -= allocation.Quota
			}
			continue
		}
		var lots []UnifiedWalletLot
		query := tx.Where("user_id = ? AND kind = ? AND remaining_quota > 0", account.UserID, kind)
		if kind == WalletCharity {
			// Expiring welfare comes first; preserve source priority within each group.
			query = query.Where("expires_at = 0 OR expires_at > ?", time.Now().Unix()).
				Order("CASE WHEN expires_at = 0 THEN 1 ELSE 0 END").
				Order("CASE WHEN source = 'community_lottery' AND expires_at > 0 THEN 0 WHEN source = 'qxchat_legacy' THEN 2 ELSE 1 END")
		}
		if err := lockForUpdate(query).Order("CASE WHEN expires_at = 0 THEN 1 ELSE 0 END, expires_at, id").Find(&lots).Error; err != nil {
			return nil, err
		}
		paidAvailable := max(int64(0), account.PaidQuota+min(int64(0), account.LegacyQuota))
		for i := range lots {
			lot := &lots[i]
			take := min(remaining, lot.RemainingQuota)
			if kind == WalletPaid {
				take = min(take, paidAvailable)
			}
			if take == 0 {
				continue
			}
			lot.RemainingQuota -= take
			if err := tx.Model(lot).Update("remaining_quota", lot.RemainingQuota).Error; err != nil {
				return nil, err
			}
			if kind == WalletPaid {
				account.PaidQuota -= take
				paidAvailable -= take
			}
			remaining -= take
			allocations = append(allocations, WalletAllocation{LotID: lot.ID, Kind: kind, Quota: take})
			if remaining == 0 {
				break
			}
		}
	}
	if (mode == WalletCommunity || mode == qxLocalMode) && remaining > 0 && account.LegacyQuota > 0 {
		take := min(remaining, account.LegacyQuota)
		account.LegacyQuota -= take
		remaining -= take
		allocations = append(allocations, WalletAllocation{Kind: WalletLegacy, Quota: take})
	}
	if remaining > 0 {
		if requireAvailable {
			return nil, ErrWalletInsufficient
		}
		// Usage already delivered beyond reservation remains an auditable API debt.
		// It is never manufactured as charity or as verified recharge principal.
		if account.LegacyQuota < -int64(common.MaxWalletQuota)+remaining {
			return nil, ErrWalletQuotaLimitExceeded
		}
		account.LegacyQuota -= remaining
		allocations = append(allocations, WalletAllocation{Kind: WalletLegacy, Quota: remaining})
	}
	for _, allocation := range allocations {
		if err := walletEntry(tx, account.UserID, operation, allocation, "debit", -allocation.Quota); err != nil {
			return nil, err
		}
	}
	return allocations, nil
}

func restoreWalletQuota(tx *gorm.DB, account *UnifiedWalletAccount, operation string, allocations []WalletAllocation, amount int64) ([]WalletAllocation, error) {
	// Undo the last sources first, so final consumption retains charity priority.
	for i := len(allocations) - 1; i >= 0 && amount > 0; i-- {
		allocation := &allocations[i]
		refund := min(amount, allocation.Quota)
		if refund == 0 {
			continue
		}
		restored := refund
		if allocation.Kind == WalletLegacy {
			account.LegacyQuota += refund
		} else if allocation.Kind == WalletQXChat {
			if len(allocation.Reference) != 64 {
				return nil, ErrWalletInvariant
			}
			// The source reconciles this committed target, preserving its original expiry.
		} else {
			var lot UnifiedWalletLot
			if err := lockForUpdate(tx).First(&lot, allocation.LotID).Error; err != nil {
				return nil, err
			}
			if lot.UserID != account.UserID || lot.Kind != allocation.Kind || refund > lot.InitialQuota-lot.RemainingQuota {
				return nil, ErrWalletInvariant
			}
			restored = min(refund, max(int64(0), lot.InitialQuota-lot.ReversedQuota-lot.RemainingQuota))
			if err := tx.Model(&lot).Update("remaining_quota", lot.RemainingQuota+restored).Error; err != nil {
				return nil, err
			}
			if allocation.Kind == WalletPaid {
				account.PaidQuota += restored
				account.LegacyQuota += refund - restored
				if refund > restored {
					if err := walletEntry(tx, account.UserID, operation, WalletAllocation{Kind: WalletLegacy}, "refund_reversal_debt", refund-restored); err != nil {
						return nil, err
					}
				}
			} else if restored != refund {
				return nil, ErrWalletInvariant
			}
		}
		if restored > 0 {
			if err := walletEntry(tx, account.UserID, operation, *allocation, "refund", restored); err != nil {
				return nil, err
			}
		}
		allocation.Quota -= refund
		amount -= refund
	}
	if amount != 0 {
		return nil, ErrWalletInvariant
	}
	return allocations, nil
}

func BeginWalletOperation(userID int, id, mode string, quota, tokenID int) error {
	if !UnifiedWalletEnabled() {
		return ErrWalletUnavailable
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		return createWalletOperationTx(tx, userID, tokenID, id, mode, quota, "reserved", true)
	})
}

func createWalletOperationTx(tx *gorm.DB, userID, tokenID int, id, mode string, quota int, state string, requireAvailable bool) error {
	if quota < 0 || quota > common.MaxWalletQuota || len(id) != 64 || tokenID < 0 || (mode != WalletAPI && mode != WalletCommunity) {
		return ErrWalletConflict
	}
	user, account, err := lockUnifiedWallet(tx, userID)
	if err != nil {
		return err
	}
	if requireAvailable && user.Status != common.UserStatusEnabled {
		return ErrWalletUnavailable
	}
	var op UnifiedWalletOperation
	err = tx.First(&op, "id = ?", id).Error
	if err == nil {
		if state == "settled" && op.UserID == userID && op.TokenID == tokenID && op.State == state && op.Mode == mode && op.Quota == int64(quota) {
			return nil
		}
		return ErrWalletDuplicate
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	allocations, err := takeWalletQuota(tx, account, id, mode, int64(quota), requireAvailable)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	op = UnifiedWalletOperation{ID: id, UserID: userID, Mode: mode, State: state, Quota: int64(quota), TokenID: tokenID, Allocations: allocations, CreatedAt: now, UpdatedAt: now}
	if err := adjustWalletToken(tx, &op, int64(quota), requireAvailable); err != nil {
		return err
	}
	if err := tx.Create(&op).Error; err != nil {
		return err
	}
	return saveUnifiedWallet(tx, user, account)
}

// ChangeWalletOperation uses an absolute target so callback retries cannot apply
// a second delta. Terminal states cannot reopen an accepted payment intention.
func ChangeWalletOperation(userID int, id string, quota int, state string, requireAvailable bool) error {
	if !UnifiedWalletEnabled() {
		return ErrWalletUnavailable
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		_, _, err := changeWalletOperationTx(tx, userID, id, quota, state, requireAvailable)
		return err
	})
}

func changeWalletOperationTx(tx *gorm.DB, userID int, id string, quota int, state string, requireAvailable bool) (int, bool, error) {
	if quota < 0 || quota > common.MaxWalletQuota || (state != "reserved" && state != "settled" && state != "refunded") || (state == "refunded" && quota != 0) {
		return 0, false, ErrWalletConflict
	}
	user, account, err := lockUnifiedWallet(tx, userID)
	if err != nil {
		return 0, false, err
	}
	var op UnifiedWalletOperation
	if err := lockForUpdate(tx).First(&op, "id = ?", id).Error; err != nil {
		return 0, false, err
	}
	if op.UserID != userID {
		return 0, false, ErrWalletConflict
	}
	if op.State != "reserved" {
		if op.State == state && op.Quota == int64(quota) {
			return 0, false, nil
		}
		return 0, false, ErrWalletConflict
	}
	delta := int64(quota) - op.Quota
	if delta > 0 {
		allocations, err := takeWalletQuota(tx, account, id, op.Mode, delta, requireAvailable)
		if err != nil {
			return 0, false, err
		}
		op.Allocations = append(op.Allocations, allocations...)
	} else if delta < 0 {
		op.Allocations, err = restoreWalletQuota(tx, account, id, op.Allocations, -delta)
		if err != nil {
			return 0, false, err
		}
	}
	if err := adjustWalletToken(tx, &op, delta, requireAvailable); err != nil {
		return 0, false, err
	}
	op.Quota, op.State, op.UpdatedAt = int64(quota), state, time.Now().Unix()
	if err := tx.Save(&op).Error; err != nil {
		return 0, false, err
	}
	if err := saveUnifiedWallet(tx, user, account); err != nil {
		return 0, false, err
	}
	return int(delta), true, nil
}

// The task quota and its source allocation change together, so callback retries
// cannot refund twice or leave a stale marker after a successful debit.
func ChangeWalletTaskQuota(task *Task, quota int, state string) (delta int, applied bool, err error) {
	if !UnifiedWalletEnabled() || task == nil || task.ID == 0 || task.PrivateData.WalletOperationID == "" {
		return 0, false, ErrWalletConflict
	}
	err = DB.Transaction(func(tx *gorm.DB) error {
		var changeErr error
		delta, applied, changeErr = changeWalletOperationTx(tx, task.UserId, task.PrivateData.WalletOperationID, quota, state, false)
		if changeErr != nil {
			return changeErr
		}
		var stored Task
		if err := lockForUpdate(tx).First(&stored, task.ID).Error; err != nil {
			return err
		}
		if stored.UserId != task.UserId || stored.PrivateData.WalletOperationID != task.PrivateData.WalletOperationID {
			return ErrWalletConflict
		}
		return tx.Model(&stored).Update("quota", quota).Error
	})
	if err == nil {
		task.Quota = quota
	}
	return
}

// Commit the delivered response, then decide under the same locks whether the
// stream has any remaining fund and token allowance for another response.
func ReserveWalletRealtimeUsage(userID int, id string, target, consumed int) (exhausted bool, err error) {
	if !UnifiedWalletEnabled() || consumed < 0 || target < consumed {
		return false, ErrWalletConflict
	}
	err = DB.Transaction(func(tx *gorm.DB) error {
		if _, _, err := changeWalletOperationTx(tx, userID, id, target, "reserved", false); err != nil {
			return err
		}
		var account UnifiedWalletAccount
		if err := tx.First(&account, "user_id = ?", userID).Error; err != nil {
			return err
		}
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			return err
		}
		var op UnifiedWalletOperation
		if err := tx.First(&op, "id = ?", id).Error; err != nil {
			return err
		}
		available := max(int64(0), account.PaidQuota+account.LegacyQuota)
		if op.Mode == WalletCommunity {
			var charity int64
			if err := tx.Model(&UnifiedWalletLot{}).Select("COALESCE(SUM(remaining_quota), 0)").Where("user_id = ? AND kind = ? AND (expires_at = 0 OR expires_at > ?)", userID, WalletCharity, time.Now().Unix()).Scan(&charity).Error; err != nil {
				return err
			}
			shared, err := qxchatWalletBalance(tx, userID)
			if err != nil {
				return err
			}
			available += charity + shared.Quota
		}
		unused := int64(target - consumed)
		exhausted = user.Status != common.UserStatusEnabled || available+unused <= 0
		if op.TokenID != 0 {
			var token Token
			if err := tx.Unscoped().First(&token, op.TokenID).Error; err != nil {
				return err
			}
			exhausted = exhausted || token.DeletedAt.Valid || token.Status != common.TokenStatusEnabled || (token.ExpiredTime != -1 && token.ExpiredTime < time.Now().Unix()) || (!token.UnlimitedQuota && int64(token.RemainQuota)+unused <= 0)
		}
		return nil
	})
	return
}

// Delivered usage without a reservation still uses one atomic fund/token write.
func ApplyWalletUsage(userID, tokenID int, id, mode string, quota int) error {
	if !UnifiedWalletEnabled() {
		return ErrWalletUnavailable
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		return createWalletOperationTx(tx, userID, tokenID, id, mode, quota, "settled", false)
	})
}

func adjustWalletToken(tx *gorm.DB, op *UnifiedWalletOperation, delta int64, requireAvailable bool) error {
	if op.TokenID == 0 || delta == 0 {
		return nil
	}
	var token Token
	err := lockForUpdate(tx.Unscoped()).First(&token, op.TokenID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && delta < 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if token.UserId != op.UserID {
		return ErrWalletConflict
	}
	if delta > 0 && requireAvailable && (token.DeletedAt.Valid || token.Status != common.TokenStatusEnabled || (token.ExpiredTime != -1 && token.ExpiredTime < time.Now().Unix())) {
		return ErrWalletUnavailable
	}
	if delta > 0 && requireAvailable && !token.UnlimitedQuota && int64(token.RemainQuota) < delta {
		return ErrWalletInsufficient
	}
	return tx.Unscoped().Model(&token).Updates(map[string]any{"remain_quota": gorm.Expr("remain_quota - ?", delta), "used_quota": gorm.Expr("used_quota + ?", delta), "accessed_time": time.Now().Unix()}).Error
}

// Existing non-request credits are deliberately legacy, never verified payment.
func UnifiedWalletDeltaTx(tx *gorm.DB, userID int, delta int64, requireAvailable bool, reference string) error {
	if delta < -int64(common.MaxWalletQuota) || delta > int64(common.MaxWalletQuota) {
		return ErrWalletQuotaLimitExceeded
	}
	user, account, err := lockUnifiedWallet(tx, userID)
	if err != nil {
		return err
	}
	if delta > 0 {
		if int64(user.Quota) > int64(common.MaxWalletQuota)-delta {
			return ErrWalletQuotaLimitExceeded
		}
		account.LegacyQuota += delta
		if err := walletEntry(tx, userID, reference, WalletAllocation{Kind: WalletLegacy}, "credit", delta); err != nil {
			return err
		}
	} else if delta < 0 {
		if _, err := takeWalletQuota(tx, account, reference, WalletAPI, -delta, requireAvailable); err != nil {
			return err
		}
	}
	return saveUnifiedWallet(tx, user, account)
}

func UnifiedWalletDelta(userID int, delta int64, requireAvailable bool) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		return UnifiedWalletDeltaTx(tx, userID, delta, requireAvailable, WalletReference("legacy-adjustment", common.NewRequestId()))
	})
}

func CreditVerifiedPaymentTx(tx *gorm.DB, userID int, quota int, topup *TopUp, updates map[string]any) error {
	user, account, err := lockUnifiedWallet(tx, userID)
	if err != nil {
		return err
	}
	if quota <= 0 || int64(user.Quota) > int64(common.MaxWalletQuota)-int64(quota) {
		return ErrWalletQuotaLimitExceeded
	}
	if topup.PaymentCurrency != "CNY" || topup.PaymentPrincipalFen <= 0 || !topup.PaymentVerified {
		if err := UnifiedWalletDeltaTx(tx, userID, int64(quota), false, WalletReference("topup", topup.TradeNo)); err != nil {
			return err
		}
		if len(updates) > 0 {
			return tx.Model(user).Updates(updates).Error
		}
		return nil
	}
	if err := recordVerifiedPaymentTx(tx, topup); err != nil {
		return err
	}
	points, err := common.WalletQuotaFromDecimalStrict(decimal.NewFromInt(topup.PaymentPrincipalFen).Mul(decimal.NewFromInt(50)))
	if err != nil {
		return err
	}
	lot := UnifiedWalletLot{UserID: userID, Kind: WalletPaid, Reference: WalletReference("topup", topup.TradeNo), Source: topup.PaymentProvider, InitialQuota: int64(quota), RemainingQuota: int64(quota), InitialPoints: int64(points), CreatedAt: time.Now().Unix()}
	if err := tx.Create(&lot).Error; err != nil {
		return err
	}
	account.PaidQuota += int64(quota)
	if err := walletEntry(tx, userID, lot.Reference, WalletAllocation{Kind: WalletPaid, LotID: lot.ID}, "payment", int64(quota)); err != nil {
		return err
	}
	if err := saveUnifiedWallet(tx, user, account); err != nil {
		return err
	}
	if len(updates) > 0 {
		return tx.Model(user).Updates(updates).Error
	}
	return nil
}

func GetUnifiedWallet(userID int) (*UnifiedWalletView, error) {
	return GetUnifiedWalletWithContext(context.Background(), userID)
}

// GetUnifiedWalletWithContext keeps display reads cancellable when the caller
// disconnects. Settlement and reservation paths continue to use their own
// transaction contexts and do not share this read path.
func GetUnifiedWalletWithContext(ctx context.Context, userID int) (*UnifiedWalletView, error) {
	view := &UnifiedWalletView{Enabled: UnifiedWalletEnabled(), Currency: "CNY", PointsPerCNY: 5000, CharityPoints: "0", PermanentPoints: "0", CharityDetailsAvailable: UnifiedWalletEnabled()}
	if !view.Enabled {
		return view, nil
	}
	db := DB.WithContext(ctx)
	err := db.Transaction(func(tx *gorm.DB) error {
		user, account, err := lockUnifiedWallet(tx, userID)
		if err != nil {
			return err
		}
		view.LegacyAPIQuota, view.PaidAPIQuota, view.TotalAPIQuota = account.LegacyQuota, account.PaidQuota, int64(user.Quota)
		var lots []UnifiedWalletLot
		if err := tx.Where("user_id = ? AND remaining_quota > 0 AND (expires_at = 0 OR expires_at > ?)", userID, time.Now().Unix()).Order("id").Find(&lots).Error; err != nil {
			return err
		}
		rate, err := UnifiedWalletQuotaPerPoint()
		if err != nil {
			return err
		}
		return fillWalletPoints(view, lots, rate)
	})
	if err == nil {
		err = addSharedWalletPoints(db, userID, view)
	}
	return view, err
}

func fillWalletPoints(view *UnifiedWalletView, lots []UnifiedWalletLot, rate int64) error {
	charity := decimal.Zero
	expiring := decimal.Zero
	for _, lot := range lots {
		if lot.Kind != WalletCharity {
			continue
		}
		if lot.InitialQuota <= 0 {
			return ErrWalletInvariant
		}
		points := decimal.NewFromInt(lot.InitialPoints).Mul(decimal.NewFromInt(lot.RemainingQuota)).Div(decimal.NewFromInt(lot.InitialQuota))
		charity = charity.Add(points)
		if lot.ExpiresAt > 0 && (view.CharityExpiringAt == nil || lot.ExpiresAt < *view.CharityExpiringAt) {
			expiry := lot.ExpiresAt
			view.CharityExpiringAt = &expiry
			expiring = points
		} else if view.CharityExpiringAt != nil && lot.ExpiresAt == *view.CharityExpiringAt {
			expiring = expiring.Add(points)
		}
	}
	if view.CharityExpiringAt != nil {
		amount := expiring.Truncate(6).String()
		view.CharityExpiringPoints = &amount
	}
	view.CharityPoints = charity.Truncate(6).String()
	view.PermanentPoints = decimal.NewFromInt(max(int64(0), view.TotalAPIQuota)).Div(decimal.NewFromInt(rate)).Truncate(6).String()
	return nil
}

func addSharedWalletPoints(db *gorm.DB, userID int, view *UnifiedWalletView) error {
	// No local wallet lock is held while reading the source balance.
	shared, sourceErr := qxchatWalletBalance(db, userID)
	if sourceErr != nil {
		return sourceErr
	}
	return mergeSharedWalletPoints(view, shared)
}

func mergeSharedWalletPoints(view *UnifiedWalletView, shared sharedWalletSnapshot) error {
	local, parseErr := decimal.NewFromString(view.CharityPoints)
	if parseErr != nil {
		return parseErr
	}
	view.CharityPoints = local.Add(shared.Points).Truncate(6).String()
	if shared.Points.IsPositive() && shared.ExpiresAt != nil && (view.CharityExpiringAt == nil || *shared.ExpiresAt <= *view.CharityExpiringAt) {
		view.CharityExpiringAt = shared.ExpiresAt
		// The shared source gives no per-batch amount for its earliest expiry.
		view.CharityExpiringPoints = nil
	}
	return nil
}

func GetUnifiedWalletLots(userID int, before int64) (*UnifiedWalletLotsView, error) {
	if !UnifiedWalletEnabled() {
		return nil, ErrWalletUnavailable
	}
	if userID <= 0 || before < 0 || before > int64(common.MaxWalletQuota) {
		return nil, ErrWalletConflict
	}
	view := &UnifiedWalletLotsView{Items: []UnifiedWalletLotView{}, SharedPoints: "0"}
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockWalletUser(tx, userID, &user); err != nil {
			return err
		}
		query := tx.Where("user_id = ? AND kind = ? AND remaining_quota > 0 AND (expires_at = 0 OR expires_at > ?)", userID, WalletCharity, time.Now().Unix())
		if before > 0 {
			query = query.Where("id < ?", before)
		}
		var lots []UnifiedWalletLot
		if err := query.Order("id DESC").Limit(51).Find(&lots).Error; err != nil {
			return err
		}
		if len(lots) > 50 {
			lots = lots[:50]
			cursor := strconv.FormatInt(lots[len(lots)-1].ID, 10)
			view.NextCursor = &cursor
		}
		for _, lot := range lots {
			if lot.InitialQuota <= 0 || lot.InitialPoints < 0 {
				return ErrWalletInvariant
			}
			points := decimal.NewFromInt(lot.InitialPoints).Mul(decimal.NewFromInt(lot.RemainingQuota)).Div(decimal.NewFromInt(lot.InitialQuota)).Truncate(6).String()
			item := UnifiedWalletLotView{ID: strconv.FormatInt(lot.ID, 10), Source: lot.Source, Points: points, CreatedAt: lot.CreatedAt}
			if lot.ExpiresAt > 0 {
				expiry := lot.ExpiresAt
				item.ExpiresAt = &expiry
			}
			view.Items = append(view.Items, item)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	shared, err := qxchatWalletBalance(DB, userID)
	if err != nil {
		return nil, err
	}
	view.SharedPoints = shared.Points.Truncate(6).String()
	return view, nil
}

func ImportQXChatWallet(request WalletImportRequest, digest string) (*UnifiedWalletReceipt, error) {
	if !UnifiedWalletEnabled() {
		return nil, ErrWalletUnavailable
	}
	if len(request.TransferID) < 16 || len(request.TransferID) > 96 || len(digest) != 64 || len(request.Lots) == 0 || len(request.Lots) > 1000 {
		return nil, ErrWalletConflict
	}
	rate, err := UnifiedWalletQuotaPerPoint()
	if err != nil {
		return nil, err
	}
	if !qxchatSourceID.MatchString(request.SourceUserID) || request.NewAPIUserID <= 0 || request.BindingVersion <= 0 {
		return nil, ErrWalletConflict
	}
	var receipt UnifiedWalletReceipt
	// A committed receipt is immutable: recovery must survive later revocation.
	err = DB.First(&receipt, "transfer_id = ?", request.TransferID).Error
	if err == nil {
		if receipt.UserID != request.NewAPIUserID || receipt.SourceUserID != request.SourceUserID || receipt.BindingVersion != request.BindingVersion || receipt.Digest != digest || receipt.Status != "credited" {
			return nil, ErrWalletConflict
		}
		return &receipt, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	err = DB.Transaction(func(tx *gorm.DB) error {
		var identity QXChatIdentity
		if err := lockForUpdate(tx).Where("source_id = ?", request.SourceUserID).First(&identity).Error; err != nil {
			return err
		}
		if identity.State != QXChatIdentityActive {
			return ErrQXChatIdentityInactive
		}
		if identity.UserID != request.NewAPIUserID || identity.AuthorityVersion != request.BindingVersion {
			return ErrWalletConflict
		}
		user, _, err := lockUnifiedWallet(tx, identity.UserID)
		if err != nil {
			return err
		}
		if user.Status != common.UserStatusEnabled {
			return ErrQXChatIdentityInactive
		}
		err = lockForUpdate(tx).First(&receipt, "transfer_id = ?", request.TransferID).Error
		if err == nil {
			if receipt.UserID != identity.UserID || receipt.SourceUserID != request.SourceUserID || receipt.BindingVersion != request.BindingVersion || receipt.Digest != digest || receipt.Status != "credited" {
				return ErrWalletConflict
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		now := time.Now().Unix()
		receipt = UnifiedWalletReceipt{TransferID: request.TransferID, SourceUserID: request.SourceUserID, UserID: identity.UserID, BindingVersion: request.BindingVersion, Status: "credited", Digest: digest, CreatedAt: now}
		seen := map[string]bool{}
		var charityQuota int64
		if err := tx.Model(&UnifiedWalletLot{}).Select("COALESCE(SUM(remaining_quota), 0)").Where("user_id = ? AND kind = ? AND (expires_at = 0 OR expires_at > ?)", identity.UserID, WalletCharity, now).Scan(&charityQuota).Error; err != nil {
			return err
		}
		for _, source := range request.Lots {
			if source.Points <= 0 || source.Points > int64(common.MaxWalletQuota)/rate || len(source.SourceLotID) == 0 || len(source.SourceLotID) > 96 || seen[source.SourceLotID] || receipt.Points > int64(common.MaxWalletQuota)-source.Points {
				return ErrWalletConflict
			}
			seen[source.SourceLotID] = true
			expires := int64(0)
			if source.ExpiresAt != nil {
				expires = *source.ExpiresAt
				if expires <= 0 {
					return ErrWalletConflict
				}
			}
			receipt.Points += source.Points
			lot := UnifiedWalletLot{UserID: identity.UserID, Kind: WalletCharity, Reference: WalletReference("qxchat", request.TransferID, source.SourceLotID), Source: "qxchat_legacy", InitialQuota: source.Points * rate, RemainingQuota: source.Points * rate, InitialPoints: source.Points, ExpiresAt: expires, CreatedAt: now}
			if expires > 0 && expires <= now {
				lot.RemainingQuota = 0
				receipt.ExpiredPoints += source.Points
			}
			if charityQuota > int64(common.MaxWalletQuota)-lot.RemainingQuota {
				return ErrWalletQuotaLimitExceeded
			}
			charityQuota += lot.RemainingQuota
			if err := tx.Create(&lot).Error; err != nil {
				return err
			}
			if err := walletEntry(tx, identity.UserID, WalletReference("qxchat", request.TransferID), WalletAllocation{Kind: WalletCharity, LotID: lot.ID}, "import", lot.RemainingQuota); err != nil {
				return err
			}
		}
		return tx.Create(&receipt).Error
	})
	return &receipt, err
}

func ChangeWalletMidjourneyQuota(task *Midjourney, quota int, state string) (delta int, applied bool, err error) {
	if !UnifiedWalletEnabled() || task == nil || task.Id == 0 || task.WalletOperationID == "" {
		return 0, false, ErrWalletConflict
	}
	err = DB.Transaction(func(tx *gorm.DB) error {
		var changeErr error
		delta, applied, changeErr = changeWalletOperationTx(tx, task.UserId, task.WalletOperationID, quota, state, false)
		if changeErr != nil {
			return changeErr
		}
		var stored Midjourney
		if err := lockForUpdate(tx).First(&stored, task.Id).Error; err != nil {
			return err
		}
		if stored.UserId != task.UserId || stored.WalletOperationID != task.WalletOperationID {
			return ErrWalletConflict
		}
		return tx.Model(&stored).Update("quota", quota).Error
	})
	if err == nil {
		task.Quota = quota
	}
	return
}
