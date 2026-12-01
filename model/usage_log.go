package model

import (
	"context"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"gorm.io/gorm"
)

// Consumption and refunds are ledger entries, not distinct model requests.
type UsageModelSummary struct {
	ModelName        string `json:"model_name"`
	ConsumeQuota     int64  `json:"consume_quota"`
	RefundQuota      int64  `json:"refund_quota"`
	ConsumeRecords   int64  `json:"consume_records"`
	RefundRecords    int64  `json:"refund_records"`
	ErrorRecords     int64  `json:"error_records,omitempty"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
}

type UserUsageLogs struct {
	Items  []UsageLogItem      `json:"items"`
	Models []UsageModelSummary `json:"models"`
}

type UsageLogItem struct {
	*Log
	ErrorCode   types.ErrorCode `json:"error_code,omitempty"`
	ErrorStatus int             `json:"error_status,omitempty"`
}

func publicUsageError(log *Log) UsageLogItem {
	// Historical content and metadata may contain provider diagnostics. Only project known public fields.
	item := UsageLogItem{Log: &Log{Id: log.Id, Type: log.Type, CreatedAt: log.CreatedAt,
		ModelName: log.ModelName, TokenName: log.TokenName, RequestId: log.RequestId, UseTime: log.UseTime}}
	var detail struct {
		Code   types.ErrorCode `json:"error_code"`
		Status int             `json:"status_code"`
	}
	if common.UnmarshalJsonStr(log.Other, &detail) != nil {
		return item
	}
	if detail.Status >= 400 && detail.Status <= 599 {
		item.ErrorStatus = detail.Status
	}
	switch detail.Code {
	case types.ErrorCodeBadRequestBody:
		item.ErrorCode = types.ErrorCodeInvalidRequest
	case types.ErrorCodeSensitiveWordsDetected:
		item.ErrorCode = types.ErrorCodePromptBlocked
	case types.ErrorCodeInvalidRequest, types.ErrorCodeRequestRejected, types.ErrorCodeResponseRejected,
		types.ErrorCodePromptBlocked, types.ErrorCodeAccessDenied, types.ErrorCodeModelNotFound, types.ErrorCodeInsufficientUserQuota:
		item.ErrorCode = detail.Code
	}
	return item
}

func GetUserUsageLogs(ctx context.Context, userID int, start, end int64, modelName *string, offset, size int, includeErrors bool) (UserUsageLogs, error) {
	result := UserUsageLogs{Items: make([]UsageLogItem, 0), Models: make([]UsageModelSummary, 0)}
	logTypes := []int{LogTypeConsume, LogTypeRefund}
	if includeErrors {
		logTypes = append(logTypes, LogTypeError)
	}
	base := func() *gorm.DB {
		return LOG_DB.WithContext(ctx).Model(&Log{}).
			Where("user_id = ? AND created_at >= ? AND created_at <= ?", userID, start, end).
			Where("type IN ?", logTypes)
	}
	modelColumn := "model_name"
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		// Model IDs must remain distinct under case-insensitive MySQL collations.
		modelColumn = "CAST(model_name AS BINARY)"
	}
	// Keep the full model list independent of the selected model and page.
	err := base().Select(modelColumn+` AS model_name,
		SUM(CASE WHEN type = ? THEN quota ELSE 0 END) AS consume_quota,
		SUM(CASE WHEN type = ? THEN quota ELSE 0 END) AS refund_quota,
		SUM(CASE WHEN type = ? THEN 1 ELSE 0 END) AS consume_records,
		SUM(CASE WHEN type = ? THEN 1 ELSE 0 END) AS refund_records,
		SUM(CASE WHEN type = ? THEN 1 ELSE 0 END) AS error_records,
		SUM(CASE WHEN type = ? THEN prompt_tokens ELSE 0 END) AS prompt_tokens,
		SUM(CASE WHEN type = ? THEN completion_tokens ELSE 0 END) AS completion_tokens`,
		LogTypeConsume, LogTypeRefund, LogTypeConsume, LogTypeRefund, LogTypeError, LogTypeConsume, LogTypeConsume).
		Group(modelColumn).Order("consume_quota DESC, model_name ASC").Scan(&result.Models).Error
	if err != nil {
		return result, err
	}
	query := base()
	if modelName != nil {
		// Model IDs are literal, including percent, underscores and slashes.
		query = query.Where(modelColumn+" = ?", *modelName)
	}
	order := "id DESC"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("")
	}
	var logs []*Log
	if err = query.Order(order).Offset(offset).Limit(size).Find(&logs).Error; err != nil {
		return result, err
	}
	formatUserLogs(logs, offset)
	for _, log := range logs {
		if log.Type == LogTypeError {
			result.Items = append(result.Items, publicUsageError(log))
		} else {
			result.Items = append(result.Items, UsageLogItem{Log: log})
		}
	}
	return result, nil
}
