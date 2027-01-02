package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUnifiedWalletQXLocal(t *testing.T) {
	unifiedWalletDatabase(t)
	t.Setenv("QXCHAT_SHARED_WALLET_ENABLED", "1")
	t.Setenv("QXCHAT_IDENTITY_ENABLED", "1")
	t.Setenv("UNIFIED_WALLET_QUOTA_PER_CNY", "500000")
	secret := strings.Repeat("test-owner", 4)
	t.Setenv("QXCHAT_IDENTITY_SECRET", secret)
	user := createReserveTestUser(t, 12345)
	identity := QXChatIdentity{SourceID: "52b34e97-7a0f-4e80-85a8-d511ed61aef5", UserID: user.Id, State: QXChatIdentityActive, AuthorityVersion: 2}
	require.NoError(t, DB.Create(&identity).Error)
	req := QXLocalRequest{UserID: user.Id, Source: identity.SourceID, Version: 2}
	charge := req
	charge.ChargeID = 42
	charge.Quota = 350
	charge.Timed = 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response, err := common.Marshal(map[string]any{"operation_id": qxOperationID(charge), "quota": 50, "state": "settled"})
		if !assert.NoError(t, err) {
			w.WriteHeader(500)
			return
		}
		hash := sha256.Sum256(response)
		proof := strings.Join([]string{"qxchat-identity-response-v1", r.Header.Get("X-QXChat-Nonce"), "200", hex.EncodeToString(hash[:])}, "\n")
		w.Header().Set("X-QXChat-Signature", common.GenerateHMACWithKey([]byte(secret), proof))
		_, _ = w.Write(response)
	}))
	defer server.Close()
	t.Setenv("QXCHAT_IDENTITY_SOURCE_URL", server.URL)
	ctx := context.Background()
	_, err := QXLocalWallet(ctx, req)
	require.Error(t, err)
	t.Setenv("QXCHAT_LOCAL_WALLET_OWNER", strconv.Itoa(user.Id))
	wrong := req
	wrong.Version = 1
	_, err = QXLocalWallet(ctx, wrong)
	require.Error(t, err)
	lot := UnifiedWalletLot{UserID: user.Id, Reference: WalletReference("timed"), Kind: WalletCharity, Source: "community_lottery", InitialQuota: 200, InitialPoints: 2, RemainingQuota: 200, ExpiresAt: time.Now().Unix() + 300}
	require.NoError(t, DB.Create(&lot).Error)
	read := func(timed, permanent int64) {
		t.Helper()
		v, e := QXLocalWallet(ctx, req)
		require.NoError(t, e)
		assert.Equal(t, timed, v.TimedBalance)
		assert.Equal(t, permanent, v.Permanent)
	}
	read(200, 12345)
	v, err := QXLocalWallet(ctx, charge)
	require.NoError(t, err)
	read(0, 12195)
	_, err = QXLocalWallet(ctx, charge)
	require.Error(t, err)
	read(0, 12195)
	var op UnifiedWalletOperation
	require.NoError(t, DB.First(&op, "id = ?", v.Operation).Error)
	require.NoError(t, DB.Model(&lot).Update("expires_at", time.Now().Unix()-10).Error)
	require.NoError(t, reconcileQXLocal(op))
	require.NoError(t, reconcileQXLocal(op))
	read(0, 12345)
	require.NoError(t, DB.First(&lot, lot.ID).Error)
	assert.Equal(t, int64(150), lot.RemainingQuota)
	assert.Less(t, lot.ExpiresAt, time.Now().Unix())
	charge.ChargeID++
	charge.Timed = 0
	charge.Quota = 12500
	_, err = QXLocalWallet(ctx, charge)
	require.Error(t, err)
	read(0, 12345)
}
