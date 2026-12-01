package model

import (
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const communityRewardSource = "community_lottery"

// PostgreSQL versions before 16 have no non-throwing JSON cast. Log.other is
// text and can contain malformed legacy values, so isolate the cast here.
func migratePostgresRewardClassifier() error {
	if !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return nil
	}
	return LOG_DB.Exec(`CREATE OR REPLACE FUNCTION newapi_is_community_reward(metadata text)
		RETURNS boolean LANGUAGE plpgsql IMMUTABLE AS $fn$
		DECLARE admin jsonb;
		BEGIN
			admin := metadata::jsonb -> 'admin_info';
			RETURN COALESCE(
				(admin ->> 'payment_method') COLLATE "C" = 'community_lottery' AND
				(admin ->> 'callback_payment_method') COLLATE "C" = 'community_lottery', false);
		EXCEPTION WHEN data_exception THEN RETURN false;
		END;
		$fn$`).Error
}

// Both administrative source fields were written by the historical grant handler.
func legacyRewardPredicate() string {
	switch common.LogDatabaseType() {
	case common.DatabaseTypePostgreSQL:
		return "CASE WHEN strpos(logs.other, 'community_lottery') > 0 OR strpos(logs.other, chr(92)) > 0 " +
			"THEN newapi_is_community_reward(logs.other) ELSE false END"
	case common.DatabaseTypeMySQL:
		valid := "IF(JSON_VALID(logs.other), logs.other, '{}')"
		return "(COALESCE(BINARY JSON_UNQUOTE(JSON_EXTRACT(" + valid + ", '$.admin_info.payment_method')), '') = 'community_lottery' AND " +
			"COALESCE(BINARY JSON_UNQUOTE(JSON_EXTRACT(" + valid + ", '$.admin_info.callback_payment_method')), '') = 'community_lottery')"
	case common.DatabaseTypeClickHouse:
		return "(isValidJSON(logs.other) AND JSONExtractString(logs.other, 'admin_info', 'payment_method') = 'community_lottery' AND " +
			"JSONExtractString(logs.other, 'admin_info', 'callback_payment_method') = 'community_lottery')"
	default:
		valid := "CASE WHEN json_valid(logs.other) THEN logs.other ELSE '{}' END"
		return "(COALESCE(json_extract(" + valid + ", '$.admin_info.payment_method'), '') = 'community_lottery' AND " +
			"COALESCE(json_extract(" + valid + ", '$.admin_info.callback_payment_method'), '') = 'community_lottery')"
	}
}

func filterRewardType(tx *gorm.DB, typ int) *gorm.DB {
	predicate := legacyRewardPredicate()
	if typ == LogTypeCommunityReward {
		return tx.Where("(logs.type = ? OR (logs.type = ? AND "+predicate+"))", LogTypeCommunityReward, LogTypeTopup)
	}
	return tx.Where("logs.type = ? AND NOT "+predicate, LogTypeTopup)
}

// Map the projected type onto Log.Type while retaining every other stored column.
// Reusing the filtering predicate keeps lists, tokens and exports in agreement.
func selectDisplayLogType(tx *gorm.DB, filteredType int) *gorm.DB {
	switch filteredType {
	case LogTypeUnknown:
		tx = tx.Select("logs.*, CASE WHEN logs.type = ? AND "+legacyRewardPredicate()+" THEN ? ELSE logs.type END AS display_type", LogTypeTopup, LogTypeCommunityReward)
	case LogTypeCommunityReward:
		tx = tx.Select("logs.*, " + strconv.Itoa(LogTypeCommunityReward) + " AS display_type")
	default:
		return tx
	}
	return tx.MapColumns(map[string]string{"type": "stored_type", "display_type": "Type"})
}
