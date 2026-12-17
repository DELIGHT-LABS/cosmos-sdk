package baseapp

import (
	"context"
	"fmt"

	abci "github.com/cometbft/cometbft/abci/types"

	"github.com/cosmos/cosmos-sdk/baseapp/state"
	"github.com/cosmos/cosmos-sdk/baseapp/txnrunner"
	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	"github.com/cosmos/cosmos-sdk/store/v2/mem"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	"github.com/cosmos/cosmos-sdk/store/v2/transient"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/mempool"
)

// ReplayBlockPrefix runs pre/begin-block and txs [0,target] from retained state
// at req.Height-1. Supply the full original request. Failed txs are results;
// a Go error means replay itself failed. decorate adds target-only context values.
//
// Requires the SDK root multistore, an SDK sequential or BlockSTM runner, matching historical handlers,
// and a parent retained throughout replay. Ephemeral stores start empty. From PreBlock
// through the target transaction, sdk.Context.IsReplay is true in ExecModeFinalize.
// x/upgrade rejects due upgrades unless explicitly skipped. Application hooks and
// result handlers must be concurrency-safe; app-specific I/O and shared process
// state are not isolated.
func (app *BaseApp) ReplayBlockPrefix(ctx context.Context, req *abci.RequestFinalizeBlock, target int, decorate func(context.Context) context.Context) (results []*abci.ExecTxResult, err error) {
	if req == nil || req.Height <= 1 || target < 0 || target >= len(req.Txs) {
		return nil, fmt.Errorf("replay requires a positive parent height and a target within the block")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run, err := app.sequentialReplayDelivery()
	if err != nil {
		return nil, err
	}
	// Block hooks (unlike RunTx) have no panic recovery boundary in delivery.
	defer func() {
		if r := recover(); r != nil {
			results, err = nil, fmt.Errorf("replaying block %d: %v", req.Height, r)
		}
	}()
	ms, parentHash, err := app.replayStore(req.Height - 1)
	if err != nil {
		return nil, err
	}
	header := app.finalizeHeader(req, parentHash)
	blockCtx := sdk.NewContext(ms, header, false, app.logger).WithContext(ctx).WithReplay(true)
	st := state.NewState(blockCtx, ms)
	if _, err := app.startFinalizeBlock(blockCtx, st, nil, header, req); err != nil {
		return nil, err
	}
	deliver := func(raw []byte, tx sdk.Tx, _ storetypes.MultiStore, i int, incarnation map[string]any) *abci.ExecTxResult {
		txCtx := app.txContext(st.Context(), execModeFinalize, raw, i)
		if i == target && decorate != nil {
			txCtx = txCtx.WithContext(decorate(txCtx.Context()))
		}
		return app.deliveryResult(app.runTx(txCtx, execModeFinalize, raw, tx, nil, incarnation, mempool.NoOpMempool{}))
	}
	results, err = run(ctx, ms, req.Txs[:target+1], deliver)
	if err != nil {
		return nil, err
	}
	return app.processTxResults(results)
}

// Select delivery semantics without invoking the live parallel scheduler.
func (app *BaseApp) sequentialReplayDelivery() (func(context.Context, storetypes.MultiStore, [][]byte, sdk.DeliverTxFunc) ([]*abci.ExecTxResult, error), error) {
	app.mu.Lock()
	defer app.mu.Unlock()
	switch runner := app.txRunner.(type) {
	case nil:
		return txnrunner.NewDefaultRunner(app.txDecoder).Run, nil
	case *txnrunner.DefaultRunner, txnrunner.DefaultRunner:
		return runner.Run, nil
	case *txnrunner.STMRunner:
		return runner.RunSequential, nil
	case txnrunner.STMRunner:
		return runner.RunSequential, nil
	default:
		return nil, fmt.Errorf("unsupported block executor %T for replay; register result post-processing with SetTxResultsHandler", runner)
	}
}

func (app *BaseApp) replayStore(height int64) (storetypes.CacheMultiStore, []byte, error) {
	source, ok := app.cms.(*rootmulti.Store)
	if !ok {
		return nil, nil, fmt.Errorf("replay requires the SDK root multistore, got %T", app.cms)
	}
	// Async pruning may leave an expired version briefly readable.
	if earliest := source.EarliestVersion(); height < earliest {
		return nil, nil, fmt.Errorf("parent height %d predates earliest retained version %d", height, earliest)
	}
	info, err := source.GetCommitInfo(height)
	if err != nil {
		return nil, nil, fmt.Errorf("loading parent commit %d: %w", height, err)
	}
	if info == nil || info.Version != height {
		return nil, nil, fmt.Errorf("missing parent commit at height %d", height)
	}
	view, err := source.CacheMultiStoreWithVersion(height)
	if err != nil {
		return nil, nil, fmt.Errorf("loading parent stores at %d: %w", height, err)
	}
	// A query view can contain dummy stores for keys added after this commit.
	versions := make(map[string]int64, len(info.StoreInfos))
	for _, si := range info.StoreInfos {
		versions[si.Name] = si.CommitId.Version
	}
	stores := make(map[storetypes.StoreKey]storetypes.CacheWrapper)
	for name, key := range source.StoreKeysByName() {
		switch source.GetStore(key).GetStoreType() {
		case storetypes.StoreTypeIAVL:
			if versions[name] != height {
				return nil, nil, fmt.Errorf("store %q unavailable at height %d", name, height)
			}
			stores[key] = view.GetStore(key)
			delete(versions, name)
		case storetypes.StoreTypeTransient:
			stores[key] = transient.NewStore()
		case storetypes.StoreTypeObject:
			stores[key] = transient.NewObjStore()
		case storetypes.StoreTypeMemory:
			stores[key] = mem.NewStore()
		default:
			return nil, nil, fmt.Errorf("store %q does not support versioned replay", key.Name())
		}
	}
	if len(versions) != 0 {
		return nil, nil, fmt.Errorf("mounted stores do not match parent commit at height %d", height)
	}
	// Tx caches write into this outer cache. Never flush it to the query view.
	return cachemulti.NewStore(stores), info.Hash(), nil
}
