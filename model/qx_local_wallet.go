package model

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Only the explicitly selected binding can charge New API from QX. Never
// include the QX portion itself here: QX already owns and locks those lots.
const qxLocalMode = "qx_local"

type QXLocalRequest struct {
	UserID   int    `json:"newapi_user_id"`
	Source   string `json:"source_id"`
	Version  int64  `json:"authority_version"`
	ChargeID int64  `json:"charge_id"`
	Quota    int64  `json:"quota"`
	Timed    int64  `json:"timed_quota"`
}
type QXLocalView struct {
	QXLocalRequest
	Rate         int64  `json:"quota_per_point"`
	TimedBalance int64  `json:"limited"`
	Permanent    int64  `json:"permanent"`
	Expires      int64  `json:"expires"`
	Operation    string `json:"operation_id"`
}

func qxOwnerEnabled(id int) bool {
	return id > 0 && os.Getenv("QXCHAT_LOCAL_WALLET_OWNER") == strconv.Itoa(id) && QXChatSharedWalletEnabled() && UnifiedWalletEnabled() && common.QXChatSourceEnabled()
}
func qxOperationID(req QXLocalRequest) string {
	return WalletReference(qxLocalMode, strconv.Itoa(req.UserID), req.Source, strconv.FormatInt(req.Version, 10), strconv.FormatInt(req.ChargeID, 10))
}
func QXLocalWallet(ctx context.Context, req QXLocalRequest) (*QXLocalView, error) {
	rate, err := UnifiedWalletQuotaPerPoint()
	if err != nil || rate != 100 || !qxOwnerEnabled(req.UserID) || !qxchatSourceID.MatchString(req.Source) || req.Version <= 0 || req.ChargeID < 0 || req.Quota < 0 || req.Quota > int64(common.MaxWalletQuota) || req.Timed < 0 || req.Timed > req.Quota || (req.ChargeID == 0) != (req.Quota == 0) {
		return nil, ErrWalletConflict
	}
	result := &QXLocalView{QXLocalRequest: req, Rate: rate}
	// QX may already hold its own account lock. Never wait indefinitely for
	// an opposing community reservation, and never call QX inside this tx.
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var user User
		var acct *UnifiedWalletAccount
		if req.ChargeID > 0 {
			u, a, e := lockUnifiedWallet(tx, req.UserID)
			if e != nil {
				return e
			}
			user = *u
			acct = a
		} else if e := tx.Select("id", "status", "quota").First(&user, req.UserID).Error; e != nil {
			return e
		}
		if user.Status != common.UserStatusEnabled {
			return ErrWalletUnavailable
		}
		owner, e := sharedWalletIdentity(tx, req.UserID)
		if e != nil || owner == nil || owner.SourceID != req.Source || owner.AuthorityVersion != req.Version {
			return ErrWalletConflict
		}
		var lots []UnifiedWalletLot
		now := time.Now().Unix()
		q := tx.Where("user_id = ? AND kind = ? AND remaining_quota > 0 AND (expires_at = 0 OR expires_at > ?)", user.Id, WalletCharity, now)
		if req.ChargeID > 0 {
			q = lockForUpdate(q)
		}
		if e := q.Find(&lots).Error; e != nil {
			return e
		}
		result.Permanent = max(int64(0), int64(user.Quota))
		timedIDs := make(map[int64]bool)
		for _, l := range lots {
			if l.InitialQuota <= 0 || l.InitialQuota != l.InitialPoints*rate || l.RemainingQuota > l.InitialQuota {
				return ErrWalletInvariant
			}
			if l.ExpiresAt == 0 {
				result.Permanent += l.RemainingQuota
				continue
			}
			timedIDs[l.ID] = true
			result.TimedBalance += l.RemainingQuota
			if result.Expires == 0 || l.ExpiresAt < result.Expires {
				result.Expires = l.ExpiresAt
			}
		}
		if req.ChargeID == 0 {
			return nil
		}
		if req.Timed != min(req.Quota, result.TimedBalance) {
			return ErrWalletConflict
		}
		result.Operation = qxOperationID(req)
		allocations, e := takeWalletQuota(tx, acct, result.Operation, qxLocalMode, req.Quota, true)
		if e != nil {
			return e
		}
		var consumed int64
		for _, a := range allocations {
			if timedIDs[a.LotID] {
				consumed += a.Quota
			}
		}
		if consumed != req.Timed {
			return ErrWalletConflict
		}
		// Negative IDs distinguish QX source rows from positive native task IDs.
		op := UnifiedWalletOperation{ID: result.Operation, UserID: user.Id, Mode: qxLocalMode, State: "reserved", Quota: req.Quota, TaskID: -req.ChargeID, Allocations: allocations, CreatedAt: now, UpdatedAt: now}
		if e := tx.Create(&op).Error; e != nil {
			return e
		}
		return saveUnifiedWallet(tx, &user, acct)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// A source row is inserted (but uncommitted) before reservation. Its locking
// read waits for QX commit or rollback. A timeout never constitutes a refund.
func reconcileQXLocal(op UnifiedWalletOperation) error {
	owner, err := sharedWalletIdentity(DB, op.UserID)
	if err != nil || owner == nil || op.Mode != qxLocalMode || op.TaskID >= 0 {
		return ErrWalletConflict
	}
	req := QXLocalRequest{UserID: op.UserID, Source: owner.SourceID, Version: owner.AuthorityVersion, ChargeID: -op.TaskID}
	if op.ID != qxOperationID(req) {
		return ErrWalletConflict
	}
	var reply struct {
		Operation string `json:"operation_id"`
		State     string `json:"state"`
		Quota     *int64 `json:"quota"`
	}
	body := map[string]any{"action": "local-charge-status", "operation_id": op.ID, "source_id": req.Source, "newapi_user_id": req.UserID, "authority_version": req.Version, "charge_id": req.ChargeID}
	if err := common.CallQXChatSource(context.Background(), common.QXChatSharedWalletPath, body, &reply); err != nil {
		return err
	}
	if reply.Operation != op.ID || reply.Quota == nil || *reply.Quota < 0 || *reply.Quota > op.Quota {
		return ErrWalletConflict
	}
	if reply.State == "pending" {
		return nil
	}
	if reply.State != "settled" && reply.State != "refunded" {
		return ErrWalletConflict
	}
	return ChangeWalletOperation(op.UserID, op.ID, int(*reply.Quota), reply.State, true)
}

func StartQXLocalSettlements() {
	id, err := strconv.Atoi(os.Getenv("QXCHAT_LOCAL_WALLET_OWNER"))
	if err != nil || !qxOwnerEnabled(id) {
		return
	}
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		var cursor string
		for range ticker.C {
			var ops []UnifiedWalletOperation
			if err := DB.Where("user_id = ? AND mode = ? AND state = ? AND id > ?", id, qxLocalMode, "reserved", cursor).Order("id").Limit(25).Find(&ops).Error; err != nil {
				common.SysError("QX local wallet polling unavailable")
				continue
			}
			for _, op := range ops {
				if err := reconcileQXLocal(op); err != nil {
					common.SysError("QX local settlement pending verification")
				}
				cursor = op.ID
			}
			if len(ops) < 25 {
				cursor = ""
			}
		}
	}()
}
