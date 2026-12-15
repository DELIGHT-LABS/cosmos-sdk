package baseapp_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	"github.com/stretchr/testify/require"

	"github.com/cosmos/cosmos-sdk/baseapp"
	baseapptestutil "github.com/cosmos/cosmos-sdk/baseapp/testutil"
	"github.com/cosmos/cosmos-sdk/baseapp/txnrunner"
	codectestutil "github.com/cosmos/cosmos-sdk/codec/testutil"
	"github.com/cosmos/cosmos-sdk/runtime"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/mempool"
	consensuskeeper "github.com/cosmos/cosmos-sdk/x/consensus/keeper"
)

type replayPool struct {
	mempool.NoOpMempool
	removals atomic.Int32
}

func (p *replayPool) RemoveWithReason(context.Context, sdk.Tx, mempool.RemoveReason) error {
	p.removals.Add(1)
	return nil
}

func TestReplayBlockPrefixWithLiveSTM(t *testing.T) {
	t.Run("pointer", func(t *testing.T) { testReplayBlockPrefixWithLiveSTM(t, true) })
	t.Run("value", func(t *testing.T) { testReplayBlockPrefixWithLiveSTM(t, false) })
}

func testReplayBlockPrefixWithLiveSTM(t *testing.T, pointer bool) {
	t.Helper()
	suite := NewBaseAppSuite(t)
	app := suite.baseApp
	runner := txnrunner.NewSTMRunner(suite.txConfig.TxDecoder(), []storetypes.StoreKey{capKey1, capKey2}, 2, false, nil)
	if pointer {
		app.SetBlockSTMTxRunner(runner)
	} else {
		app.SetBlockSTMTxRunner(*runner)
	}
	var processed []int
	app.SetTxResultsHandler(func(results []*abci.ExecTxResult) ([]*abci.ExecTxResult, error) {
		processed = append(processed, len(results))
		// Return new results, like an application patching block-wide event indexes.
		out := make([]*abci.ExecTxResult, len(results))
		eventIndex := 0
		for i, result := range results {
			copy := *result
			copy.Info = fmt.Sprintf("first event %d", eventIndex)
			eventIndex += len(result.Events)
			out[i] = &copy
		}
		return out, nil
	})
	type observerKey struct{}
	key := []byte("count")
	baseapptestutil.RegisterCounterServer(app.MsgServiceRouter(), mockCounterServer{func(ctx context.Context, msg *baseapptestutil.MsgCounter) (*baseapptestutil.MsgCreateCounterResponse, error) {
		s := sdk.UnwrapSDKContext(ctx)
		if s.IncarnationCache() == nil {
			return nil, fmt.Errorf("missing incarnation cache")
		}
		if observe, ok := s.Value(observerKey{}).(func(int)); ok {
			observe(s.TxIndex())
		}
		store := s.KVStore(capKey1)
		count := getIntFromStore(t, store, key)
		if count != msg.Counter {
			return nil, fmt.Errorf("counter %d, expected %d", count, msg.Counter)
		}
		setIntOnStore(store, key, count+1)
		return &baseapptestutil.MsgCreateCounterResponse{}, nil
	}})
	_, err := app.InitChain(&abci.RequestInitChain{ConsensusParams: &cmtproto.ConsensusParams{}})
	require.NoError(t, err)
	_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 1})
	require.NoError(t, err)
	_, err = app.Commit()
	require.NoError(t, err)
	encode := func(n int64) []byte {
		raw, err := suite.txConfig.TxEncoder()(newTxCounter(t, suite.txConfig, n, n))
		require.NoError(t, err)
		return raw
	}
	req := &abci.RequestFinalizeBlock{Height: 2, Txs: [][]byte{encode(0), {0xff}, encode(99), encode(1), encode(2)}}
	actual, err := app.FinalizeBlock(req)
	require.NoError(t, err)
	for i, r := range actual.TxResults {
		require.Equal(t, i != 1 && i != 2, r.IsOK(), "tx %d: %s", i, r.Log)
	}
	_, err = app.Commit()
	require.NoError(t, err)
	var calls, targetCalls []int
	ctx := context.WithValue(t.Context(), observerKey{}, func(i int) { calls = append(calls, i) })
	results, err := app.ReplayBlockPrefix(ctx, req, 3, func(ctx context.Context) context.Context {
		return context.WithValue(ctx, observerKey{}, func(i int) {
			calls = append(calls, i)
			targetCalls = append(targetCalls, i)
		})
	})
	require.NoError(t, err)
	require.Equal(t, actual.TxResults[:4], results)
	require.Equal(t, []int{0, 2, 3}, calls)
	require.Equal(t, []int{3}, targetCalls)
	require.NotEmpty(t, results[3].Info)
	require.Equal(t, []int{0, 5, 4}, processed)
	_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 3})
	require.NoError(t, err)
	require.Equal(t, []int{0, 5, 4, 0}, processed)
}

func TestReplayBlockPrefixRejectsOpaqueRunner(t *testing.T) {
	suite := NewBaseAppSuite(t)
	opaque := struct{ sdk.TxRunner }{txnrunner.NewDefaultRunner(suite.txConfig.TxDecoder())}
	suite.baseApp.SetBlockSTMTxRunner(opaque)
	_, err := suite.baseApp.ReplayBlockPrefix(t.Context(), &abci.RequestFinalizeBlock{
		Height: 2, Txs: [][]byte{{0xff}},
	}, 0, nil)
	require.ErrorContains(t, err, "unsupported block executor")
}

func TestReplayBlockPrefix(t *testing.T) {
	pool := new(replayPool)
	memKey := storetypes.NewMemoryStoreKey("mem")
	transKey := storetypes.NewTransientStoreKey("trans")
	objKey := storetypes.NewObjectStoreKey("obj")
	key := []byte("counter")
	anteKey := []byte("sequence")
	type observerKey struct{}
	type replayKey struct{}
	checkMode := func(ctx sdk.Context) {
		t.Helper()
		require.Equal(t, sdk.ExecModeFinalize, ctx.ExecMode())
		require.Equal(t, ctx.Value(replayKey{}) != nil, ctx.IsReplay())
	}
	ps := consensuskeeper.NewKeeper(codectestutil.CodecOptions{}.NewCodec(), runtime.NewKVStoreService(capKey2), "", nil).ParamsStore
	suite := newBaseAppSuite(t, ps, baseapp.SetMempool(pool), baseapp.EnableBlockGasMeter(), func(app *baseapp.BaseApp) {
		app.MountStores(memKey, transKey, objKey)
		app.CommitMultiStore().AddListeners([]storetypes.StoreKey{capKey1})
		app.SetPreBlocker(func(ctx sdk.Context, req *abci.RequestFinalizeBlock) (*sdk.ResponsePreBlock, error) {
			checkMode(ctx)
			if req.Height == 2 {
				require.False(t, ctx.KVStore(memKey).Has(key))
				require.False(t, ctx.TransientStore(transKey).Has(key))
				require.False(t, ctx.ObjectStore(objKey).Has(key))
				ctx.KVStore(memKey).Set(key, []byte("pre"))
				require.EqualValues(t, 5000000, ctx.ConsensusParams().Block.MaxGas)
				params := cmtproto.ConsensusParams{Block: &cmtproto.BlockParams{MaxGas: 10000000}}
				return &sdk.ResponsePreBlock{ConsensusParamsChanged: true}, ps.Set(ctx, params)
			}
			return &sdk.ResponsePreBlock{}, nil
		})
		app.SetBeginBlocker(func(ctx sdk.Context) (sdk.BeginBlock, error) {
			checkMode(ctx)
			if ctx.BlockHeight() == 2 {
				require.EqualValues(t, 10000000, ctx.ConsensusParams().Block.MaxGas)
				ctx.TransientStore(transKey).Set(key, ctx.KVStore(memKey).Get(key))
				ctx.ObjectStore(objKey).Set(key, "begin")
			}
			return sdk.BeginBlock{}, nil
		})
		ante := anteHandlerTxTest(t, capKey1, anteKey)
		app.SetAnteHandler(func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
			checkMode(ctx)
			return ante(ctx, tx, simulate)
		})
		app.SetPostHandler(func(ctx sdk.Context, _ sdk.Tx, simulate, success bool) (sdk.Context, error) {
			require.False(t, simulate)
			checkMode(ctx)
			// Include state and gas observed before settlement in the result.
			settled := getIntFromStore(t, ctx.KVStore(capKey2), key)
			setIntOnStore(ctx.KVStore(capKey2), key, settled+1)
			ctx.EventManager().EmitEvent(sdk.NewEvent("settle", sdk.NewAttribute("prior", fmt.Sprint(settled)),
				sdk.NewAttribute("blockGas", fmt.Sprint(ctx.BlockGasMeter().GasConsumed()))))
			if ctx.BlockHeight() == 2 {
				require.Equal(t, []byte("pre"), ctx.TransientStore(transKey).Get(key))
				require.Equal(t, "begin", ctx.ObjectStore(objKey).Get(key))
				require.Len(t, ctx.VoteInfos(), 1)
				require.Equal(t, 5, ctx.TxCount())
				require.Equal(t, ctx.TxIndex() != 2, success)
			}
			if observe, ok := ctx.Value(observerKey{}).(func(sdk.Context, int64)); ok {
				observe(ctx, settled)
			}
			return ctx, nil
		})
	})
	app := suite.baseApp
	counter := CounterServerImpl{t, capKey1, key}
	baseapptestutil.RegisterCounterServer(app.MsgServiceRouter(), mockCounterServer{func(ctx context.Context, msg *baseapptestutil.MsgCounter) (*baseapptestutil.MsgCreateCounterResponse, error) {
		checkMode(sdk.UnwrapSDKContext(ctx))
		if msg.Counter == 99 {
			return nil, fmt.Errorf("second message failed")
		}
		return counter.IncrementCounter(ctx, msg)
	}})
	encode := func(seq int64, msgs ...int64) []byte {
		tx, err := suite.txConfig.TxEncoder()(newTxCounter(t, suite.txConfig, seq, msgs...))
		require.NoError(t, err)
		return tx
	}
	_, err := app.InitChain(&abci.RequestInitChain{ConsensusParams: &cmtproto.ConsensusParams{Block: &cmtproto.BlockParams{MaxGas: 5000000}}})
	require.NoError(t, err)
	_, err = app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 1, Txs: [][]byte{encode(0, 0)}})
	require.NoError(t, err)
	_, err = app.Commit()
	require.NoError(t, err)
	parent := app.LastCommitID()
	req := &abci.RequestFinalizeBlock{
		Height: 2, Time: time.Unix(123, 0).UTC(), Hash: []byte("block 2"),
		DecidedLastCommit: abci.CommitInfo{Votes: []abci.VoteInfo{{}}},
		Txs:               [][]byte{encode(1, 1), {0xff}, encode(2, 2, 99), encode(3, 2), encode(4, 3)},
	}
	actual, err := app.FinalizeBlock(req)
	require.NoError(t, err)
	for i, result := range actual.TxResults {
		require.Equal(t, i != 1 && i != 2, result.IsOK(), "tx %d: %s", i, result.Log)
	}
	_, err = app.Commit()
	require.NoError(t, err)
	live := app.LastCommitID()
	require.NotEqual(t, parent.Hash, live.Hash)
	cms := app.CommitMultiStore()
	cms.PopStateCache()
	cms.GetKVStore(transKey).Set(key, []byte("live"))
	cms.GetObjKVStore(objKey).Set(key, "live")
	removals := pool.removals.Load()
	t.Run("parallel requests", func(t *testing.T) {
		t.Run("live delivery", func(t *testing.T) {
			t.Parallel()
			_, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{Height: 3})
			require.NoError(t, err)
		})
		for n := range 6 {
			t.Run(fmt.Sprint(n), func(t *testing.T) {
				t.Parallel()
				target := 2 + n%2
				calls := 0
				replayCtx := context.WithValue(t.Context(), replayKey{}, true)
				got, err := app.ReplayBlockPrefix(replayCtx, req, target, func(ctx context.Context) context.Context {
					return context.WithValue(ctx, observerKey{}, func(ctx sdk.Context, settled int64) {
						require.True(t, ctx.IsReplay())
						calls++
						require.Equal(t, target, ctx.TxIndex())
						require.Equal(t, parent.Hash, ctx.HeaderInfo().AppHash)
						require.Equal(t, req.Hash, ctx.HeaderHash())
						require.Equal(t, req.Time, ctx.BlockTime())
						require.EqualValues(t, 10000000, ctx.BlockGasMeter().Limit())
						require.EqualValues(t, 2, settled)
					})
				})
				require.NoError(t, err)
				require.Equal(t, actual.TxResults[:target+1], got)
				require.Equal(t, 1, calls)
			})
		}
	})
	require.Equal(t, live, app.LastCommitID())
	require.Equal(t, removals, pool.removals.Load())
	require.Empty(t, cms.PopStateCache())
	require.Equal(t, []byte("pre"), cms.GetKVStore(memKey).Get(key))
	require.Equal(t, []byte("live"), cms.GetKVStore(transKey).Get(key))
	require.Equal(t, "live", cms.GetObjKVStore(objKey).Get(key))
	require.EqualValues(t, 5, getIntFromStore(t, cms.GetKVStore(capKey1), anteKey))
	for _, h := range []int64{1, 100} {
		bad := *req
		bad.Height = h
		_, err := app.ReplayBlockPrefix(t.Context(), &bad, 0, nil)
		require.Error(t, err)
	}
	require.NoError(t, cms.(*rootmulti.Store).PruneStores(1))
	_, err = app.ReplayBlockPrefix(t.Context(), req, 0, nil)
	require.Error(t, err, "pruned parent must never fall back to latest")
}
