package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestTopUpHistoryCategories(t *testing.T) {
	useScheduledChannelDatabase(t)
	require.NoError(t, DB.AutoMigrate(&TopUp{}))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&TopUp{})) })
	now := common.GetTimestamp()
	user := 23
	receipts := []TopUp{
		{UserId: user, TradeNo: "paid", PaymentMethod: "alipay", CreateTime: now},
		{UserId: user, TradeNo: "legacy-provider", PaymentProvider: "community_lottery", Amount: 123, CreateTime: now - topUpQueryWindowSeconds - 1},
		{UserId: user, TradeNo: "legacy-method", PaymentMethod: "community_lottery", Amount: 90, CreateTime: now},
		{UserId: user + 1, TradeNo: "another-user", PaymentProvider: "community_lottery", CreateTime: now},
		{UserId: user, TradeNo: "points", PaymentProvider: "community_lottery", CreateTime: now, LotteryCredit: &CommunityLotteryCreditSnapshot{Points: "725", ExpiresAt: now + 86400}},
		{UserId: user, TradeNo: "amount", PaymentProvider: "community_lottery", Amount: 250, CreateTime: now, LotteryCredit: &CommunityLotteryCreditSnapshot{Points: "999", ExpiresAt: now + 86400}},
	}
	require.NoError(t, DB.Create(&receipts).Error)
	page := &common.PageInfo{Page: 1, PageSize: 2}
	query := func(owner *int, key, category string, wantTotal int64, numbers ...string) []*TopUp {
		t.Helper()
		rows, total, err := FindTopUpHistory(owner, key, category, page)
		require.NoError(t, err)
		require.Equal(t, wantTotal, total)
		require.Len(t, rows, len(numbers))
		for i, expected := range numbers {
			require.Equal(t, expected, rows[i].TradeNo)
		}
		return rows
	}
	rows := query(&user, "", "community", 3, "amount", "points")
	require.Empty(t, rows[0].RewardPoints)
	require.Equal(t, int64(250), rows[0].Amount)
	require.Equal(t, "725", rows[1].RewardPoints)
	require.Equal(t, now+86400, rows[1].RewardExpiresAt)
	require.Equal(t, now+86400, rows[0].RewardExpiresAt)
	page.Page = 2
	query(&user, "", "community", 3, "legacy-method")
	page.Page = 1
	query(&user, "", "gateway", 1, "paid")
	query(nil, "legacy%", "community", 2, "legacy-method", "legacy-provider")
	query(nil, "legacy%", "gateway", 0)
	query(nil, "", "", 6, "amount", "points")
	query(&user, "another-user", "community", 0)
	_, _, err := FindTopUpHistory(nil, "", "typo", page)
	require.Error(t, err)
}
