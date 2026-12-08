package chain

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"
)

type fakeEthClient struct {
	mu           sync.Mutex
	header       *types.Header
	gasPrice     *big.Int
	gasTipCap    *big.Int
	pendingNonce uint64
	balances     map[common.Address]*big.Int
	sentTxs      []*types.Transaction
	sendFn       func(ctx context.Context, tx *types.Transaction) error
	lookupFn     func(hash common.Hash) (*types.Transaction, bool, error)
}

func (f *fakeEthClient) HeaderByNumber(_ context.Context, _ *big.Int) (*types.Header, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.header, nil
}

func (f *fakeEthClient) PendingNonceAt(_ context.Context, _ common.Address) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pendingNonce, nil
}

func (f *fakeEthClient) SuggestGasPrice(_ context.Context) (*big.Int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return new(big.Int).Set(f.gasPrice), nil
}

func (f *fakeEthClient) SuggestGasTipCap(_ context.Context) (*big.Int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return new(big.Int).Set(f.gasTipCap), nil
}

func (f *fakeEthClient) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sendFn != nil {
		if err := f.sendFn(ctx, tx); err != nil {
			return err
		}
	}
	f.sentTxs = append(f.sentTxs, tx)
	return nil
}

func (f *fakeEthClient) TransactionByHash(_ context.Context, hash common.Hash) (*types.Transaction, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lookupFn != nil {
		return f.lookupFn(hash)
	}
	for _, tx := range f.sentTxs {
		if tx.Hash() == hash {
			return tx, true, nil
		}
	}
	return nil, false, ethereum.NotFound
}

func (f *fakeEthClient) BalanceAt(_ context.Context, account common.Address, _ *big.Int) (*big.Int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if bal, ok := f.balances[account]; ok {
		return new(big.Int).Set(bal), nil
	}
	return big.NewInt(0), nil
}

func TestTxBuilderLegacyAndEIP1559(t *testing.T) {
	privateKey, err := crypto.HexToECDSA("976f9f7772781ff6d1c93941129d417c49a209c674056a3cf5e27e225ee55fa8")
	require.NoError(t, err)
	toAddress := common.HexToAddress("0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B")

	t.Run("legacy transaction", func(t *testing.T) {
		client := &fakeEthClient{
			header:    &types.Header{},
			gasPrice:  big.NewInt(1_000_000_000),
			gasTipCap: big.NewInt(0),
		}
		supports1559, err := checkEIP1559Support(context.Background(), client)
		require.NoError(t, err)
		require.False(t, supports1559)

		builder := newTxBuildWithClient(client, privateKey, big.NewInt(1337), supports1559)
		txHash, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.NoError(t, err)
		require.Len(t, client.sentTxs, 1)
		require.Equal(t, txHash, client.sentTxs[0].Hash())
		require.Equal(t, uint8(types.LegacyTxType), client.sentTxs[0].Type())
		require.Equal(t, uint64(1), builder.nonce)
	})

	t.Run("eip1559 with zero base fee uses gas price floor", func(t *testing.T) {
		client := &fakeEthClient{
			header:    &types.Header{BaseFee: big.NewInt(0)},
			gasPrice:  big.NewInt(500_000_000),
			gasTipCap: big.NewInt(0),
		}
		supports1559, err := checkEIP1559Support(context.Background(), client)
		require.NoError(t, err)
		require.True(t, supports1559)

		builder := newTxBuildWithClient(client, privateKey, big.NewInt(17771), supports1559)
		txHash, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(5000))
		require.NoError(t, err)
		require.Len(t, client.sentTxs, 1)
		require.Equal(t, txHash, client.sentTxs[0].Hash())
		require.Equal(t, uint8(types.DynamicFeeTxType), client.sentTxs[0].Type())
		require.Equal(t, big.NewInt(500_000_000), client.sentTxs[0].GasFeeCap())
	})
}

func TestTxBuilderRetriesOnStaleNonce(t *testing.T) {
	privateKey, err := crypto.HexToECDSA("976f9f7772781ff6d1c93941129d417c49a209c674056a3cf5e27e225ee55fa8")
	require.NoError(t, err)
	toAddress := common.HexToAddress("0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B")

	attempts := 0
	client := &fakeEthClient{
		header:       &types.Header{BaseFee: big.NewInt(1_000_000_000)},
		gasPrice:     big.NewInt(2_000_000_000),
		gasTipCap:    big.NewInt(100_000_000),
		pendingNonce: 7,
	}
	client.sendFn = func(_ context.Context, tx *types.Transaction) error {
		attempts++
		if tx.Nonce() < 7 {
			return errors.New("nonce too low: next nonce 7, tx nonce 0")
		}
		return nil
	}

	builder := newTxBuildWithClient(client, privateKey, big.NewInt(17771), true)
	require.Equal(t, uint64(0), builder.nonce)

	txHash, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
	require.NoError(t, err)
	require.Equal(t, 2, attempts)
	require.Len(t, client.sentTxs, 1)
	require.Equal(t, uint64(7), client.sentTxs[0].Nonce())
	require.Equal(t, txHash, client.sentTxs[0].Hash())
	require.Equal(t, uint64(8), builder.nonce)
}

func TestTxBuilderEnforcesMaxGasPrice(t *testing.T) {
	privateKey, err := crypto.HexToECDSA("976f9f7772781ff6d1c93941129d417c49a209c674056a3cf5e27e225ee55fa8")
	require.NoError(t, err)
	toAddress := common.HexToAddress("0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B")

	t.Run("rejects excessive legacy gas price before signing or sending", func(t *testing.T) {
		client := &fakeEthClient{
			header:   &types.Header{},
			gasPrice: MustParseGwei("250"), // > 100 Gwei default cap
		}
		builder := newTxBuildWithClient(client, privateKey, big.NewInt(1337), false)
		_, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.ErrorIs(t, err, ErrGasPriceTooHigh)
		require.Empty(t, client.sentTxs)
		require.Equal(t, uint64(0), builder.nonce)
	})

	t.Run("rejects excessive EIP-1559 fee quote and zero-base-fee fallback", func(t *testing.T) {
		client := &fakeEthClient{
			header:    &types.Header{BaseFee: MustParseGwei("40")},
			gasTipCap: MustParseGwei("30"), // 40*2 + 30 = 110 Gwei > 100 Gwei
			gasPrice:  MustParseGwei("1"),
		}
		builder := newTxBuildWithClient(client, privateKey, big.NewInt(17771), true)
		_, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.ErrorIs(t, err, ErrGasPriceTooHigh)
		require.Empty(t, client.sentTxs)

		// Zero-base-fee fallback exceeding custom 10 Gwei limit
		zeroBaseClient := &fakeEthClient{
			header:    &types.Header{BaseFee: big.NewInt(0)},
			gasTipCap: big.NewInt(0),
			gasPrice:  MustParseGwei("25"),
		}
		cappedBuilder := newTxBuildWithClient(zeroBaseClient, privateKey, big.NewInt(17771), true, WithMaxGasPrice(MustParseGwei("10")))
		_, err = cappedBuilder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.ErrorIs(t, err, ErrGasPriceTooHigh)
		require.Empty(t, zeroBaseClient.sentTxs)
	})

	t.Run("allows disabling ceiling explicitly with nil or zero", func(t *testing.T) {
		client := &fakeEthClient{
			header:   &types.Header{},
			gasPrice: MustParseGwei("500"),
		}
		builder := newTxBuildWithClient(client, privateKey, big.NewInt(1337), false, WithMaxGasPrice(nil))
		txHash, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.NoError(t, err)
		require.Len(t, client.sentTxs, 1)
		require.Equal(t, txHash, client.sentTxs[0].Hash())
	})
}

func TestTxBuilderReconcilesLostRPCAckAndDetachesCallerCancel(t *testing.T) {
	privateKey, err := crypto.HexToECDSA("976f9f7772781ff6d1c93941129d417c49a209c674056a3cf5e27e225ee55fa8")
	require.NoError(t, err)
	toAddress := common.HexToAddress("0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B")

	t.Run("caller canceling request mid-broadcast does not abort SendTransaction", func(t *testing.T) {
		callerCtx, callerCancel := context.WithCancel(context.Background())
		defer callerCancel()

		client := &fakeEthClient{
			header:    &types.Header{BaseFee: MustParseGwei("1")},
			gasTipCap: MustParseGwei("1"),
			gasPrice:  MustParseGwei("2"),
		}
		client.sendFn = func(sendCtx context.Context, _ *types.Transaction) error {
			callerCancel()
			require.NoError(t, sendCtx.Err(), "broadcast context must be detached from caller cancellation")
			return nil
		}

		builder := newTxBuildWithClient(client, privateKey, big.NewInt(17771), true)
		txHash, err := builder.Transfer(callerCtx, toAddress.Hex(), big.NewInt(1000))
		require.NoError(t, err)
		require.Len(t, client.sentTxs, 1)
		require.Equal(t, txHash, client.sentTxs[0].Hash())
		require.Equal(t, uint64(1), builder.nonce)
	})

	t.Run("lost RPC acknowledgement recovers accepted transaction without double send", func(t *testing.T) {
		client := &fakeEthClient{
			header:    &types.Header{BaseFee: MustParseGwei("1")},
			gasTipCap: MustParseGwei("1"),
			gasPrice:  MustParseGwei("2"),
		}
		sendCalls := 0
		client.sendFn = func(_ context.Context, tx *types.Transaction) error {
			sendCalls++
			// Node accepts tx into mempool and advances pending nonce, then HTTP reply times out.
			client.sentTxs = append(client.sentTxs, tx)
			client.pendingNonce = tx.Nonce() + 1
			return context.DeadlineExceeded
		}

		builder := newTxBuildWithClient(client, privateKey, big.NewInt(17771), true)
		txHash, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.NoError(t, err)
		require.Equal(t, 1, sendCalls)
		require.Len(t, client.sentTxs, 1)
		require.Equal(t, txHash, client.sentTxs[0].Hash())
		require.Equal(t, uint64(1), builder.nonce)
	})

	t.Run("total RPC blackout after broadcast returns ErrBroadcastUncertain", func(t *testing.T) {
		client := &fakeEthClient{
			header:    &types.Header{BaseFee: MustParseGwei("1")},
			gasTipCap: MustParseGwei("1"),
			gasPrice:  MustParseGwei("2"),
		}
		client.sendFn = func(_ context.Context, _ *types.Transaction) error {
			return context.DeadlineExceeded
		}
		client.lookupFn = func(_ common.Hash) (*types.Transaction, bool, error) {
			return nil, false, context.DeadlineExceeded
		}

		builder := newTxBuildWithClient(client, privateKey, big.NewInt(17771), true)
		_, err := builder.Transfer(context.Background(), toAddress.Hex(), big.NewInt(1000))
		require.ErrorIs(t, err, ErrBroadcastUncertain)
	})
}
