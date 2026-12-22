package model

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommunityWalletReservationUsesOriginalLotRate(t *testing.T) {
	unifiedWalletDatabase(t)
	t.Setenv("QXCHAT_SHARED_WALLET_ENABLED", "0")
	t.Setenv("UNIFIED_WALLET_QUOTA_PER_CNY", "500000")
	user := createReserveTestUser(t, 100)
	// This lot was granted at 50 quota/point. Permanent credit now uses 100.
	require.NoError(t, DB.Create(&UnifiedWalletLot{
		UserID: user.Id, Kind: WalletCharity, Source: "community_lottery", Reference: WalletReference("original-rate"),
		InitialQuota: 100, RemainingQuota: 100, InitialPoints: 2, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}).Error)
	first := WalletReference("mixed-reservation")
	require.NoError(t, BeginWalletOperation(user.Id, first, WalletCommunity, 150, 0))
	summary, err := GetCommunityWalletSummary(t.Context(), user.Id)
	require.NoError(t, err)
	assert.Equal(t, "2.5", summary.ReservedPoints)
	assert.Equal(t, "0", summary.CharitySpent)
	assert.Equal(t, "0.5", summary.PermanentPoints)

	// Settle only half the historical lot and reserve some of the restored
	// points again. Both states now refer to the same original lot.
	require.NoError(t, ChangeWalletOperation(user.Id, first, 50, "settled", false))
	second := WalletReference("restored-reservation")
	require.NoError(t, BeginWalletOperation(user.Id, second, WalletCommunity, 25, 0))
	summary, err = GetCommunityWalletSummary(t.Context(), user.Id)
	require.NoError(t, err)
	assert.Equal(t, "0.5", summary.ReservedPoints)
	assert.Equal(t, "1", summary.CharitySpent)
	assert.Equal(t, "0.5", summary.CharityPoints)
	assert.Equal(t, "0", summary.PermanentSpent)

	require.NoError(t, ChangeWalletOperation(user.Id, second, 0, "refunded", false))
	summary, err = GetCommunityWalletSummary(t.Context(), user.Id)
	require.NoError(t, err)
	assert.Equal(t, "0", summary.ReservedPoints)
	assert.Equal(t, "1", summary.CharityPoints)
	assert.Equal(t, "1", summary.CharitySpent)
}
