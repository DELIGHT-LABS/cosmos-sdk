package replay_test

import (
	"math/rand"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	"github.com/hashicorp/go-metrics"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/simapp"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/telemetry"
	"github.com/cosmos/cosmos-sdk/testutil/mock"
	"github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

func TestReplayBlockPrefixTelemetry(t *testing.T) {
	pv := mock.NewPV()
	pubKey, err := pv.GetPubKey()
	require.NoError(t, err)
	valSet := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(pubKey, 1)})
	key := secp256k1.GenPrivKey()
	sender := sdk.AccAddress(key.PubKey().Address())
	recipient := sdk.AccAddress(secp256k1.GenPrivKey().PubKey().Address())
	app := simapp.SetupWithGenesisValSet(t, valSet,
		[]authtypes.GenesisAccount{authtypes.NewBaseAccount(sender, key.PubKey(), 0, 0)},
		banktypes.Balance{Address: sender.String(), Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 100_000_000))})
	ctx := app.NewContext(false)
	account := app.AccountKeeper.GetAccount(ctx, sender)
	validators, err := app.StakingKeeper.GetAllValidators(ctx)
	require.NoError(t, err)
	require.Len(t, validators, 1)
	_, err = app.Commit()
	require.NoError(t, err)

	send := banktypes.NewMsgSend(sender, recipient, sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 10)))
	delegate := stakingtypes.NewMsgDelegate(sender.String(), validators[0].OperatorAddress, sdk.NewInt64Coin(sdk.DefaultBondDenom, 20))
	req := &abci.RequestFinalizeBlock{Height: 2}
	rng := rand.New(rand.NewSource(1))
	for i, msg := range []sdk.Msg{send, delegate} {
		tx, err := sims.GenSignedMockTx(rng, app.TxConfig(), []sdk.Msg{msg}, nil, 500_000, app.ChainID(),
			[]uint64{account.GetAccountNumber()}, []uint64{uint64(i)}, key)
		require.NoError(t, err)
		raw, err := app.TxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		req.Txs = append(req.Txs, raw)
	}

	// This package has its own test process: initialize telemetry once for both executions.
	cfg := metrics.DefaultConfig("")
	cfg.EnableHostname = false
	cfg.EnableRuntimeMetrics = false
	sink := metrics.NewInmemSink(time.Hour, 2*time.Hour)
	_, err = metrics.NewGlobal(cfg, sink)
	require.NoError(t, err)
	telemetry.EnableTelemetry() //nolint:staticcheck // Exercise the legacy SDK metrics sink.

	results, err := app.ReplayBlockPrefix(t.Context(), req, 1, nil)
	require.NoError(t, err)
	require.Len(t, results, 2)
	for _, result := range results {
		require.True(t, result.IsOK(), result.Log)
		require.NotEmpty(t, result.Events)
	}
	for _, interval := range sink.Data() {
		require.Empty(t, interval.Counters)
		require.Empty(t, interval.Gauges)
		require.Empty(t, interval.Samples)
	}

	live, err := app.FinalizeBlock(req)
	require.NoError(t, err)
	require.Equal(t, live.TxResults, results)
	liveCtx := app.NewContext(false)
	require.True(t, app.AccountKeeper.HasAccount(liveCtx, recipient))
	require.Equal(t, send.Amount, app.BankKeeper.GetAllBalances(liveCtx, recipient))
	data := sink.Data()
	interval := data[len(data)-1]
	require.Contains(t, interval.Counters, "new.account")
	require.Contains(t, interval.Counters, "staking.delegate")
	require.Equal(t, 1, interval.Counters["new.account"].Count)
	require.Equal(t, 1, interval.Counters["staking.delegate"].Count)
	require.Equal(t, float32(10), interval.Gauges["tx.msg.send;denom="+sdk.DefaultBondDenom].Value)
	require.Equal(t, float32(20), interval.Gauges["tx.msg."+sdk.MsgTypeURL(delegate)+";denom="+sdk.DefaultBondDenom].Value)
}
