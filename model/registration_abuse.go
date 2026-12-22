package model

import (
	"errors"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const RegistrationDeviceLimit = 5

var maintenanceWelfarePeriod = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,95}$`)

var ErrAbusePolicyConflict = errors.New("source policy changed; refresh and retry")
var ErrInvalidAbuseRequest = errors.New("invalid registration protection request")

type RegistrationAbuseError struct{ Code, Reason string }

func (e *RegistrationAbuseError) Error() string { return e.Reason }

// This is supplied only by the HTTP boundary, never decoded from a user payload.
type RegistrationSource struct{ DeviceID, IPAddress string }

// No user foreign key: deleting an account must not restore a registration slot.
type RegistrationAccountSource struct {
	UserID                int    `gorm:"primaryKey;autoIncrement:false"`
	DeviceID              string `gorm:"type:varchar(36);index;not null"`
	IPAddress             string `gorm:"type:varchar(64);index;not null"`
	RegisteredAt          int64  `gorm:"type:bigint;index;not null"`
	HeldSignupQuota       int64  `gorm:"type:bigint;not null"`
	SignupBonusReleasedAt int64  `gorm:"type:bigint;not null"`
}

type RegistrationSourcePolicy struct {
	Kind               string `gorm:"type:varchar(8);primaryKey"`
	SourceKey          string `gorm:"type:varchar(64);primaryKey"`
	RegistrationPolicy string `gorm:"type:varchar(8);not null"`
	WelfarePolicy      string `gorm:"type:varchar(8);not null"`
	Version            int64  `gorm:"type:bigint;not null"`
	Reason             string `gorm:"type:varchar(1200);not null"`
	UpdatedBy          int
	LastSeenAt         int64 `gorm:"type:bigint;index;not null"`
	UpdatedAt          int64 `gorm:"type:bigint;not null;autoUpdateTime:false"`
}

type RegistrationSourceObservation struct {
	Kind         string `gorm:"type:varchar(8);primaryKey"`
	SourceKey    string `gorm:"type:varchar(64);primaryKey"`
	UserID       int    `gorm:"primaryKey;autoIncrement:false;index"`
	RegisteredAt int64  `gorm:"type:bigint;not null"`
	LastSeenAt   int64  `gorm:"type:bigint;index;not null"`
}

type RegistrationSourceAudit struct {
	ReleasedSignupQuota int64  `gorm:"type:bigint;not null"`
	ID                  int64  `gorm:"primaryKey"`
	Kind                string `gorm:"type:varchar(8);not null"`
	SourceKey           string `gorm:"type:varchar(64);index;not null"`
	ActorID             int    `gorm:"not null"`
	Action              string `gorm:"type:varchar(32);not null"`
	Version             int64  `gorm:"type:bigint;not null"`
	Reason              string `gorm:"type:varchar(1200);not null"`
	CreatedAt           int64  `gorm:"type:bigint;not null"`
}

// The owner is scoped to one benefit period, not a lifetime ban on a household.
type WelfareDeviceClaim struct {
	Scope     string `gorm:"type:varchar(24);primaryKey"`
	Period    string `gorm:"type:varchar(96);primaryKey"`
	DeviceID  string `gorm:"type:varchar(36);primaryKey"`
	UserID    int    `gorm:"index;not null"`
	CreatedAt int64  `gorm:"type:bigint;not null"`
}

type WelfareEligibility struct {
	Allowed   bool   `json:"allowed"`
	Code      string `json:"code"`
	Reason    string `json:"reason"`
	Automatic bool   `json:"automatic"`
}

func NormalizeRegistrationIP(value string) string {
	ip, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil || ip.Zone() != "" {
		return ""
	}
	return ip.Unmap().String()
}

func ValidRegistrationDeviceID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.Version() == 4 && id.String() == value
}

func ValidateWelfareScope(scope, period string) bool {
	switch scope {
	case "new-user":
		return period == "registration"
	case "checkin", "lottery":
		day, err := time.Parse("2006-01-02", period)
		return err == nil && day.Format("2006-01-02") == period
	case "maintenance":
		return maintenanceWelfarePeriod.MatchString(period)
	default:
		return false
	}
}

func lockRegistrationSource(tx *gorm.DB, kind, key string) (*RegistrationSourcePolicy, error) {
	row := RegistrationSourcePolicy{Kind: kind, SourceKey: key, RegistrationPolicy: "default", WelfarePolicy: "default"}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return nil, err
	}
	if err := lockForUpdate(tx).Where("kind = ? AND source_key = ?", kind, key).First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func prepareRegistrationSourceTx(tx *gorm.DB, source *RegistrationSource) error {
	if source == nil {
		return nil
	} // Imports and existing-account identity provisioning are not new registrations.
	if !ValidRegistrationDeviceID(source.DeviceID) || (source.IPAddress == "" || NormalizeRegistrationIP(source.IPAddress) != source.IPAddress) {
		return ErrInvalidAbuseRequest
	}
	device, err := lockRegistrationSource(tx, "device", source.DeviceID)
	if err != nil {
		return err
	}
	ip, err := lockRegistrationSource(tx, "ip", source.IPAddress)
	if err != nil {
		return err
	}
	if device.RegistrationPolicy == "block" || ip.RegistrationPolicy == "block" {
		return &RegistrationAbuseError{Code: "REGISTRATION_SOURCE_RESTRICTED", Reason: "Registration from this browser or network requires administrator review"}
	}
	if device.RegistrationPolicy != "allow" {
		// Use a current read after the device lock, including MySQL REPEATABLE READ.
		var registrations []RegistrationAccountSource
		if err := lockForUpdate(tx).Select("user_id").Where("device_id = ?", source.DeviceID).Limit(RegistrationDeviceLimit).Find(&registrations).Error; err != nil {
			return err
		}
		if len(registrations) >= RegistrationDeviceLimit {
			return &RegistrationAbuseError{Code: "DEVICE_REGISTRATION_LIMIT", Reason: "This browser has reached the account registration limit; use an existing account or contact an administrator"}
		}
	}
	return nil
}

func recordRegistrationObservationTx(tx *gorm.DB, userID int, source RegistrationSource, registeredAt int64) error {
	now := time.Now().Unix()
	for _, item := range []struct{ kind, key string }{{"device", source.DeviceID}, {"ip", source.IPAddress}} {
		if _, err := lockRegistrationSource(tx, item.kind, item.key); err != nil {
			return err
		}
		if err := tx.Model(&RegistrationSourcePolicy{}).Where("kind = ? AND source_key = ?", item.kind, item.key).Update("last_seen_at", now).Error; err != nil {
			return err
		}
		row := RegistrationSourceObservation{Kind: item.kind, SourceKey: item.key, UserID: userID, RegisteredAt: registeredAt, LastSeenAt: now}
		updates := map[string]any{"last_seen_at": now}
		if registeredAt > 0 {
			updates["registered_at"] = registeredAt
		}
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "kind"}, {Name: "source_key"}, {Name: "user_id"}}, DoUpdates: clause.Assignments(updates)}).Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

func recordRegistrationSourceTx(tx *gorm.DB, user *User) error {
	if user.RegistrationSource == nil {
		return nil
	}
	source := *user.RegistrationSource
	row := RegistrationAccountSource{UserID: user.Id, DeviceID: source.DeviceID, IPAddress: source.IPAddress, RegisteredAt: time.Now().Unix()}
	if err := tx.Create(&row).Error; err != nil {
		return err
	}
	if err := recordRegistrationObservationTx(tx, user.Id, source, row.RegisteredAt); err != nil {
		return err
	}
	if user.Quota > 0 {
		decision, err := welfareEligibilityTx(tx, user.Id, "new-user", "registration", true)
		if err != nil {
			return err
		}
		if !decision.Allowed {
			// Keep the exact promised gift for a later audited manual release.
			if err := tx.Model(&row).Update("held_signup_quota", user.Quota).Error; err != nil {
				return err
			}
			user.Quota = 0
			user.RegistrationBonusHeld = true
			return tx.Model(user).Update("quota", 0).Error
		}
	}
	return nil
}

func RecordRegistrationLogin(userID int, source RegistrationSource) error {
	if userID <= 0 || !ValidRegistrationDeviceID(source.DeviceID) || (source.IPAddress == "" || NormalizeRegistrationIP(source.IPAddress) != source.IPAddress) {
		return ErrInvalidAbuseRequest
	}
	return DB.Transaction(func(tx *gorm.DB) error { return recordRegistrationObservationTx(tx, userID, source, 0) })
}

func readRegistrationPolicy(tx *gorm.DB, kind, key string) (*RegistrationSourcePolicy, error) {
	var row RegistrationSourcePolicy
	err := tx.Where("kind = ? AND source_key = ?", kind, key).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &RegistrationSourcePolicy{RegistrationPolicy: "default", WelfarePolicy: "default"}, nil
	}
	return &row, err
}

func welfareEligibilityTx(tx *gorm.DB, userID int, scope, period string, reserve bool) (WelfareEligibility, error) {
	allowed := WelfareEligibility{Allowed: true, Code: "", Reason: "", Automatic: false}
	if !ValidateWelfareScope(scope, period) || userID <= 0 {
		return allowed, ErrInvalidAbuseRequest
	}
	policy, err := readRegistrationPolicy(tx, "user", strconv.Itoa(userID))
	if err != nil {
		return allowed, err
	}
	if policy.WelfarePolicy == "block" {
		return WelfareEligibility{Allowed: false, Code: "WELFARE_REVIEW_REQUIRED", Reason: "当前账号的免费福利需管理员审核，正常登录和充值余额不受影响。"}, nil
	}
	if policy.WelfarePolicy == "allow" {
		return allowed, nil
	}
	var source RegistrationAccountSource
	err = tx.First(&source, "user_id = ?", userID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return allowed, nil
	} // No retroactive restrictions on historical users.
	if err != nil {
		return allowed, err
	}
	if scope != "new-user" {
		// Only CNY has a verified net-payment/refund ledger; other currencies require manual review.
		var paid int64
		receipts := tx.Model(&UnifiedWalletPaymentReceipt{}).Select("top_up_id")
		if err := tx.Model(&TopUp{}).Where("user_id = ? AND status = ? AND payment_verified = ? AND payment_positive = ? AND payment_reference <> '' AND payment_provider IN ? AND payment_currency = 'CNY' AND payment_principal_fen > payment_refunded_fen AND payment_refunded_fen >= 0 AND id IN (?)", userID, common.TopUpStatusSuccess, true, true, []string{PaymentProviderEpay, PaymentProviderStripe, PaymentProviderCreem, PaymentProviderWaffo, PaymentProviderWaffoPancake}, receipts).Count(&paid).Error; err != nil {
			return allowed, err
		}
		if paid > 0 {
			return allowed, nil
		}
	}
	if reserve {
		if _, err := lockRegistrationSource(tx, "device", source.DeviceID); err != nil {
			return allowed, err
		}
	}
	var claim WelfareDeviceClaim
	claimQuery := tx
	if reserve {
		claimQuery = lockForUpdate(tx)
	}
	err = claimQuery.Where("scope = ? AND period = ? AND device_id = ?", scope, period, source.DeviceID).First(&claim).Error
	if err == nil {
		if claim.UserID != userID {
			return WelfareEligibility{Allowed: false, Code: "WELFARE_REVIEW_REQUIRED", Reason: "此浏览器关联的其他新账号已领取本期免费福利，如为家庭或共享设备，请联系管理员核实放行。", Automatic: true}, nil
		}
		return allowed, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return allowed, err
	}
	if reserve {
		claim = WelfareDeviceClaim{Scope: scope, Period: period, DeviceID: source.DeviceID, UserID: userID, CreatedAt: time.Now().Unix()}
		if err := tx.Create(&claim).Error; err != nil {
			return allowed, err
		}
	}
	return allowed, nil
}

func CheckWelfareEligibility(userID int, scope, period string) (WelfareEligibility, error) {
	var user User
	if err := DB.Select("id").Where("id = ? AND status = ?", userID, common.UserStatusEnabled).First(&user).Error; err != nil {
		return WelfareEligibility{}, err
	}
	return welfareEligibilityTx(DB, userID, scope, period, false)
}

// CheckinAccountBinding reads the current email and presence of other bindings
// in one snapshot. Do not load provider identifiers or credential material.
func CheckinAccountBinding(userID int) (email string, unbound bool, err error) {
	var state struct {
		Email string
		Bound bool
	}
	err = DB.Model(&User{}).Select(`email, CASE WHEN
		TRIM(github_id) <> '' OR TRIM(discord_id) <> '' OR TRIM(oidc_id) <> '' OR
		TRIM(wechat_id) <> '' OR TRIM(telegram_id) <> '' OR TRIM(linux_do_id) <> '' OR
		EXISTS (?) OR EXISTS (?) OR EXISTS (?) OR EXISTS (?) THEN 1 ELSE 0 END AS bound`,
		DB.Model(&UserOAuthBinding{}).Select("1").Where("user_id = ? AND TRIM(provider_user_id) <> ''", userID),
		// Exclude provisioned identity-only mappings, as in GetUserLoginIdentifiers.
		DB.Model(&QXChatIdentity{}).Select("1").Where("user_id = ? AND state = ? AND TRIM(source_email) <> ''", userID, QXChatIdentityActive),
		DB.Model(&TwoFA{}).Select("1").Where("user_id = ? AND is_enabled = ?", userID, true),
		DB.Model(&PasskeyCredential{}).Select("1").Where("user_id = ?", userID),
	).Where("id = ? AND status = ?", userID, common.UserStatusEnabled).Take(&state).Error
	if err != nil {
		return "", false, err
	}
	email = NormalizeEmail(state.Email)
	return email, email == "" && !state.Bound, nil
}

type AbuseAccountView struct {
	ID           int    `json:"id"`
	Username     string `json:"username"`
	Email        string `json:"email"`
	CreatedAt    int64  `json:"created_at"`
	RegisteredAt int64  `json:"registered_at"`
	LastSeenAt   int64  `json:"last_seen_at"`
}
type AbuseSourceView struct {
	Kind               string             `json:"kind"`
	Key                string             `json:"key"`
	RegistrationPolicy string             `json:"registration_policy"`
	WelfarePolicy      string             `json:"welfare_policy"`
	Version            int64              `json:"version"`
	Reason             string             `json:"reason"`
	UpdatedAt          int64              `json:"updated_at"`
	RegistrationCount  int64              `json:"registration_count"`
	AccountCount       int64              `json:"account_count"`
	LastSeenAt         int64              `json:"last_seen_at"`
	RiskFlags          []string           `json:"risk_flags"`
	Accounts           []AbuseAccountView `json:"accounts"`
}
type AbuseSourcesView struct {
	Items    []AbuseSourceView `json:"items"`
	Total    int64             `json:"total"`
	Page     int               `json:"page"`
	PageSize int               `json:"page_size"`
}

func registrationSourceView(kind, key string) (AbuseSourceView, error) {
	row := AbuseSourceView{Kind: kind, Key: key, RegistrationPolicy: "default", WelfarePolicy: "default", RiskFlags: []string{}, Accounts: []AbuseAccountView{}}
	policy, err := readRegistrationPolicy(DB, kind, key)
	if err != nil {
		return row, err
	}
	row.RegistrationPolicy, row.WelfarePolicy, row.Version, row.Reason, row.UpdatedAt = policy.RegistrationPolicy, policy.WelfarePolicy, policy.Version, policy.Reason, policy.UpdatedAt
	if kind == "user" {
		var user User
		if err := DB.Unscoped().Select("id", "username", "email", "created_at", "last_login_at").First(&user, "id = ?", key).Error; err != nil {
			return row, err
		}
		var source RegistrationAccountSource
		if err := DB.First(&source, "user_id = ?", user.Id).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return row, err
		}
		row.AccountCount = 1
		if source.UserID > 0 {
			row.RegistrationCount = 1
		}
		row.LastSeenAt = max(user.LastLoginAt, source.RegisteredAt)
		row.Accounts = append(row.Accounts, AbuseAccountView{ID: user.Id, Username: user.Username, Email: user.Email, CreatedAt: user.CreatedAt, RegisteredAt: source.RegisteredAt, LastSeenAt: row.LastSeenAt})
		return row, nil
	}
	query := DB.Model(&RegistrationSourceObservation{}).Where("kind = ? AND source_key = ?", kind, key)
	if err := query.Count(&row.AccountCount).Error; err != nil {
		return row, err
	}
	var summary struct{ LastSeenAt int64 }
	if err := DB.Model(&RegistrationSourceObservation{}).Where("kind = ? AND source_key = ?", kind, key).Select("COALESCE(MAX(last_seen_at),0) AS last_seen_at").Scan(&summary).Error; err != nil {
		return row, err
	}
	row.LastSeenAt = summary.LastSeenAt
	column := "device_id"
	if kind == "ip" {
		column = "ip_address"
	}
	if err := DB.Model(&RegistrationAccountSource{}).Where(column+" = ?", key).Count(&row.RegistrationCount).Error; err != nil {
		return row, err
	}
	if row.AccountCount > 1 {
		row.RiskFlags = append(row.RiskFlags, "multi_account")
	}
	var hour, day int64
	if err := DB.Model(&RegistrationAccountSource{}).Where(column+" = ? AND registered_at > ?", key, time.Now().Unix()-3600).Count(&hour).Error; err != nil {
		return row, err
	}
	if err := DB.Model(&RegistrationAccountSource{}).Where(column+" = ? AND registered_at > ?", key, time.Now().Unix()-86400).Count(&day).Error; err != nil {
		return row, err
	}
	if hour >= 3 || day >= 10 {
		row.RiskFlags = append(row.RiskFlags, "registration_burst")
	}
	var observations []RegistrationSourceObservation
	if err := DB.Where("kind = ? AND source_key = ?", kind, key).Order("last_seen_at DESC, user_id DESC").Limit(50).Find(&observations).Error; err != nil {
		return row, err
	}
	ids := make([]int, 0, len(observations))
	for _, observation := range observations {
		ids = append(ids, observation.UserID)
	}
	var users []User
	if len(ids) > 0 {
		if err := DB.Unscoped().Select("id", "username", "email", "created_at").Where("id IN ?", ids).Find(&users).Error; err != nil {
			return row, err
		}
	}
	byID := make(map[int]User, len(users))
	for _, user := range users {
		byID[user.Id] = user
	}
	for _, observation := range observations {
		user, exists := byID[observation.UserID]
		if !exists {
			continue
		}
		row.Accounts = append(row.Accounts, AbuseAccountView{ID: user.Id, Username: user.Username, Email: user.Email, CreatedAt: user.CreatedAt, RegisteredAt: observation.RegisteredAt, LastSeenAt: observation.LastSeenAt})
	}
	return row, nil
}

func ListRegistrationSources(kind, search string, page int) (*AbuseSourcesView, error) {
	if (kind != "device" && kind != "ip" && kind != "user") || page < 1 || page > 100000 || utf8.RuneCountInString(search) > 100 {
		return nil, ErrInvalidAbuseRequest
	}
	view := &AbuseSourcesView{Items: []AbuseSourceView{}, Page: page, PageSize: 20}
	search = strings.TrimSpace(search)
	keys := []string{}
	users := DB.Unscoped().Model(&User{})
	if search != "" {
		users = users.Where("username LIKE ? OR email LIKE ? OR id = ?", "%"+search+"%", "%"+search+"%", intOrZero(search))
	}
	if kind == "user" {
		if err := users.Count(&view.Total).Error; err != nil {
			return nil, err
		}
		var rows []User
		if err := users.Select("id").Order("id DESC").Offset((page - 1) * 20).Limit(20).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			keys = append(keys, strconv.Itoa(row.Id))
		}
	} else {
		query := DB.Model(&RegistrationSourcePolicy{}).Where("kind = ?", kind)
		if search != "" {
			associations := DB.Model(&RegistrationSourceObservation{}).Select("source_key").Where("kind = ? AND user_id IN (?)", kind, users.Select("id"))
			query = query.Where("source_key LIKE ? OR source_key IN (?)", "%"+search+"%", associations)
		}
		if err := query.Count(&view.Total).Error; err != nil {
			return nil, err
		}
		if err := query.Order("last_seen_at DESC, updated_at DESC, source_key ASC").Offset((page-1)*20).Limit(20).Pluck("source_key", &keys).Error; err != nil {
			return nil, err
		}
	}
	for _, key := range keys {
		row, err := registrationSourceView(kind, key)
		if err != nil {
			return nil, err
		}
		view.Items = append(view.Items, row)
	}
	return view, nil
}

func intOrZero(raw string) int {
	number, err := strconv.Atoi(raw)
	if err != nil || number < 1 {
		return 0
	}
	return number
}

func UpdateRegistrationPolicy(actor int, kind, key, action, reason string, expected int64) (*AbuseSourceView, error) {
	reason = strings.TrimSpace(reason)
	if actor <= 0 || expected < 0 || expected >= common.MaxWalletQuota || reason == "" || utf8.RuneCountInString(reason) > 300 || strings.ContainsFunc(reason, unicode.IsControl) {
		return nil, ErrInvalidAbuseRequest
	}
	if kind == "device" {
		if !ValidRegistrationDeviceID(key) {
			return nil, ErrInvalidAbuseRequest
		}
	} else if kind == "ip" {
		if NormalizeRegistrationIP(key) != key || key == "" {
			return nil, ErrInvalidAbuseRequest
		}
	} else if kind == "user" {
		if strconv.Itoa(intOrZero(key)) != key || key == "0" {
			return nil, ErrInvalidAbuseRequest
		}
	} else {
		return nil, ErrInvalidAbuseRequest
	}
	policy := "default"
	switch action {
	case "allow_registration", "allow_welfare":
		policy = "allow"
	case "block_registration", "block_welfare":
		policy = "block"
	case "reset_registration", "reset_welfare":
	default:
		return nil, ErrInvalidAbuseRequest
	}
	if (kind == "user") != strings.HasSuffix(action, "_welfare") {
		return nil, ErrInvalidAbuseRequest
	}
	releasedSignupQuota := 0
	err := DB.Transaction(func(tx *gorm.DB) error {
		if kind == "user" {
			var user User
			if err := lockWalletUser(tx, intOrZero(key), &user); err != nil {
				return err
			}
		}
		row, err := lockRegistrationSource(tx, kind, key)
		if err != nil {
			return err
		}
		if row.Version != expected {
			return ErrAbusePolicyConflict
		}
		field := "registration_policy"
		if kind == "user" {
			field = "welfare_policy"
		}
		now := time.Now().Unix()
		updated := tx.Model(&RegistrationSourcePolicy{}).Where("kind = ? AND source_key = ? AND version = ?", kind, key, expected).Updates(map[string]any{field: policy, "version": expected + 1, "reason": reason, "updated_by": actor, "updated_at": now})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrAbusePolicyConflict
		}
		if action == "allow_welfare" {
			var source RegistrationAccountSource
			err := lockForUpdate(tx).First(&source, "user_id = ?", intOrZero(key)).Error
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if source.HeldSignupQuota < 0 || source.HeldSignupQuota > common.MaxWalletQuota {
				return ErrWalletQuotaLimitExceeded
			}
			if source.HeldSignupQuota > 0 {
				releasedSignupQuota = int(source.HeldSignupQuota)
				if err := creditTopUpQuota(tx, source.UserID, releasedSignupQuota, nil); err != nil {
					return err
				}
				if err := tx.Model(&source).Updates(map[string]any{"held_signup_quota": 0, "signup_bonus_released_at": now}).Error; err != nil {
					return err
				}
			}
		}
		return tx.Create(&RegistrationSourceAudit{Kind: kind, SourceKey: key, ActorID: actor, Action: action, Version: expected + 1, Reason: reason, CreatedAt: now, ReleasedSignupQuota: int64(releasedSignupQuota)}).Error
	})
	if err != nil {
		return nil, err
	}
	if releasedSignupQuota > 0 {
		syncCreditUserQuotaCache(intOrZero(key), releasedSignupQuota, "registration bonus review")
		RecordLog(intOrZero(key), LogTypeSystem, common.NewMessage("New user sign-up bonus released after administrator review"))
	}
	view, err := registrationSourceView(kind, key)
	return &view, err
}
