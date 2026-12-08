package chain

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
)

const (
	transferGasLimit          = uint64(21_000)
	eip1559BaseFeeMultiplier  = 2
	DefaultStartupTimeout     = 20 * time.Second
	DefaultRPCTimeout         = 15 * time.Second
	nonceRefreshTimeout       = 5 * time.Second
	txLookupTimeout           = 5 * time.Second
	DefaultMaxGasPriceGwei    = "100"

	rpcDialTimeout            = 5 * time.Second
	rpcTCPKeepAlive           = 30 * time.Second
	rpcDualStackFallbackDelay = 200 * time.Millisecond
	rpcMaxIdleConns           = 16
	rpcMaxIdleConnsPerHost    = 8
	rpcIdleConnTimeout        = 25 * time.Second
	rpcTLSHandshakeTimeout    = 5 * time.Second
	rpcExpectContinueTimeout  = 1 * time.Second
)

var (
	ErrGasPriceTooHigh    = errors.New("quoted gas fee exceeds configured maximum")
	ErrBroadcastUncertain = errors.New("transaction broadcast outcome is uncertain")
)

type Option func(*TxBuild)

// WithMaxGasPrice sets the maximum allowed gas price / EIP-1559 fee cap in wei.
// Passing nil or <= 0 disables the local fee ceiling.
func WithMaxGasPrice(maxWei *big.Int) Option {
	return func(b *TxBuild) {
		if maxWei == nil || maxWei.Sign() <= 0 {
			b.maxGasPrice = nil
			return
		}
		b.maxGasPrice = new(big.Int).Set(maxWei)
	}
}

// WithRPCTimeout sets the per-attempt RPC timeout for fee estimation and transaction broadcast.
func WithRPCTimeout(timeout time.Duration) Option {
	return func(b *TxBuild) {
		if timeout > 0 {
			b.rpcTimeout = timeout
		}
	}
}

type TxBuilder interface {
	Sender() common.Address
	Transfer(ctx context.Context, to string, value *big.Int) (common.Hash, error)
	BalanceAt(ctx context.Context, address common.Address) (*big.Int, error)
	SenderBalance(ctx context.Context) (*big.Int, error)
}

type ethTransactor interface {
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	PendingNonceAt(ctx context.Context, account common.Address) (uint64, error)
	SuggestGasPrice(ctx context.Context) (*big.Int, error)
	SuggestGasTipCap(ctx context.Context) (*big.Int, error)
	SendTransaction(ctx context.Context, tx *types.Transaction) error
	TransactionByHash(ctx context.Context, hash common.Hash) (tx *types.Transaction, isPending bool, err error)
	BalanceAt(ctx context.Context, account common.Address, blockNumber *big.Int) (*big.Int, error)
}

type TxBuild struct {
	sem             *semaphore.Weighted
	client          ethTransactor
	privateKey      *ecdsa.PrivateKey
	signer          types.Signer
	fromAddress     common.Address
	nonce           uint64
	supportsEIP1559 bool
	maxGasPrice     *big.Int
	rpcTimeout      time.Duration
}

func NewTxBuilder(provider string, privateKey *ecdsa.PrivateKey, chainID *big.Int, opts ...Option) (TxBuilder, error) {
	probeBuilder := &TxBuild{rpcTimeout: DefaultRPCTimeout}
	for _, opt := range opts {
		if opt != nil {
			opt(probeBuilder)
		}
	}

	startupLimit := max(DefaultStartupTimeout, probeBuilder.rpcTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), startupLimit)
	defer cancel()

	rpcClient, err := rpc.DialOptions(ctx, provider, rpc.WithHTTPClient(newRPCHTTPClient(probeBuilder.rpcTimeout)))
	if err != nil {
		return nil, err
	}

	client := ethclient.NewClient(rpcClient)

	if chainID == nil {
		chainID, err = client.ChainID(ctx)
		if err != nil {
			client.Close()
			return nil, fmt.Errorf("query chain ID: %w", err)
		}
	}

	supportsEIP1559, err := checkEIP1559Support(ctx, client)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("inspect latest block header: %w", err)
	}

	txBuilder := newTxBuildWithClient(client, privateKey, chainID, supportsEIP1559, opts...)
	if err := txBuilder.refreshNonce(ctx); err != nil {
		client.Close()
		return nil, fmt.Errorf("query initial account nonce: %w", err)
	}

	return txBuilder, nil
}

func newTxBuildWithClient(client ethTransactor, privateKey *ecdsa.PrivateKey, chainID *big.Int, supportsEIP1559 bool, opts ...Option) *TxBuild {
	b := &TxBuild{
		sem:             semaphore.NewWeighted(1),
		client:          client,
		privateKey:      privateKey,
		signer:          types.NewLondonSigner(chainID),
		fromAddress:     crypto.PubkeyToAddress(privateKey.PublicKey),
		supportsEIP1559: supportsEIP1559,
		maxGasPrice:     MustParseGwei(DefaultMaxGasPriceGwei),
		rpcTimeout:      DefaultRPCTimeout,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}

	return b
}

func (b *TxBuild) Sender() common.Address {
	return b.fromAddress
}

func (b *TxBuild) BalanceAt(ctx context.Context, address common.Address) (*big.Int, error) {
	return b.client.BalanceAt(ctx, address, nil)
}

func (b *TxBuild) SenderBalance(ctx context.Context) (*big.Int, error) {
	return b.client.BalanceAt(ctx, b.fromAddress, nil)
}

func (b *TxBuild) Transfer(ctx context.Context, to string, value *big.Int) (common.Hash, error) {
	if value == nil || value.Sign() <= 0 {
		return common.Hash{}, fmt.Errorf("invalid transfer value: must be positive")
	}

	if err := b.sem.Acquire(ctx, 1); err != nil {
		return common.Hash{}, err
	}
	defer b.sem.Release(1)

	toAddress := common.HexToAddress(to)

	txHash, err := b.sendAttempt(ctx, &toAddress, value, transferGasLimit, b.nonce)
	if err == nil {
		b.nonce++
		return txHash, nil
	}
	if errors.Is(err, ErrBroadcastUncertain) || errors.Is(err, ErrGasPriceTooHigh) {
		return common.Hash{}, err
	}

	prevNonce := b.nonce
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nonceRefreshTimeout)
	refreshErr := b.refreshNonce(refreshCtx)
	cancel()

	if refreshErr == nil && isNonceError(err) && b.nonce != prevNonce {
		log.WithFields(log.Fields{
			"oldNonce": prevNonce,
			"newNonce": b.nonce,
		}).Warn("Retrying transaction once after nonce resync")

		retryHash, retryErr := b.sendAttempt(ctx, &toAddress, value, transferGasLimit, b.nonce)
		if retryErr == nil {
			b.nonce++
			return retryHash, nil
		}

		return common.Hash{}, retryErr
	}

	return common.Hash{}, err
}

func (b *TxBuild) attemptTimeout() time.Duration {
	if b.rpcTimeout > 0 {
		return b.rpcTimeout
	}
	return DefaultRPCTimeout
}

func (b *TxBuild) sendAttempt(parentCtx context.Context, to *common.Address, value *big.Int, gasLimit uint64, nonce uint64) (common.Hash, error) {
	attemptLimit := b.attemptTimeout()
	prepCtx, prepCancel := context.WithTimeout(parentCtx, attemptLimit)
	defer prepCancel()

	var (
		unsignedTx *types.Transaction
		err        error
	)

	if b.supportsEIP1559 {
		unsignedTx, err = b.buildEIP1559Tx(prepCtx, to, value, gasLimit, nonce)
	} else {
		unsignedTx, err = b.buildLegacyTx(prepCtx, to, value, gasLimit, nonce)
	}

	if err != nil {
		return common.Hash{}, err
	}

	signedTx, err := types.SignTx(unsignedTx, b.signer, b.privateKey)
	if err != nil {
		return common.Hash{}, err
	}

	if err := parentCtx.Err(); err != nil {
		return common.Hash{}, err
	}

	baseCtx := context.WithoutCancel(parentCtx)
	sendCtx, sendCancel := context.WithTimeout(baseCtx, attemptLimit)
	err = b.client.SendTransaction(sendCtx, signedTx)
	sendCancel()

	if err == nil || isAlreadyKnownError(err) {
		return signedTx.Hash(), nil
	}

	if isDefiniteRejectionError(err) {
		return common.Hash{}, err
	}

	return b.reconcileAmbiguousSend(baseCtx, signedTx, err)
}

func (b *TxBuild) reconcileAmbiguousSend(baseCtx context.Context, signedTx *types.Transaction, sendErr error) (common.Hash, error) {
	txHash := signedTx.Hash()

	checkCtx, checkCancel := context.WithTimeout(baseCtx, txLookupTimeout)
	foundTx, _, lookupErr := b.client.TransactionByHash(checkCtx, txHash)
	checkCancel()

	if lookupErr == nil && foundTx != nil {
		log.WithField("txHash", txHash.Hex()).Warn("Recovered accepted transaction after lost RPC acknowledgement")
		return txHash, nil
	}

	if lookupErr != nil && !errors.Is(lookupErr, ethereum.NotFound) {
		b.syncNonceBestEffort(baseCtx)
		return common.Hash{}, fmt.Errorf("%w (tx=%s): %v", ErrBroadcastUncertain, txHash.Hex(), sendErr)
	}

	retryCtx, retryCancel := context.WithTimeout(baseCtx, b.attemptTimeout())
	retryErr := b.client.SendTransaction(retryCtx, signedTx)
	retryCancel()

	if retryErr == nil || isAlreadyKnownError(retryErr) {
		return txHash, nil
	}

	if isNonceError(retryErr) {
		verifyCtx, verifyCancel := context.WithTimeout(baseCtx, txLookupTimeout)
		verifyTx, _, verifyErr := b.client.TransactionByHash(verifyCtx, txHash)
		verifyCancel()

		if verifyErr == nil && verifyTx != nil {
			return txHash, nil
		}

		return common.Hash{}, retryErr
	}

	if isDefiniteRejectionError(retryErr) {
		return common.Hash{}, retryErr
	}

	b.syncNonceBestEffort(baseCtx)

	return common.Hash{}, fmt.Errorf("%w (tx=%s): %v", ErrBroadcastUncertain, txHash.Hex(), retryErr)
}

func (b *TxBuild) syncNonceBestEffort(baseCtx context.Context) {
	refreshCtx, cancel := context.WithTimeout(baseCtx, nonceRefreshTimeout)

	defer cancel()

	_ = b.refreshNonce(refreshCtx)
}

func (b *TxBuild) buildEIP1559Tx(ctx context.Context, to *common.Address, value *big.Int, gasLimit uint64, nonce uint64) (*types.Transaction, error) {
	header, err := b.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return nil, err
	}

	if header.BaseFee == nil {
		return b.buildLegacyTx(ctx, to, value, gasLimit, nonce)
	}

	if header.BaseFee.Sign() < 0 {
		return nil, fmt.Errorf("invalid negative base fee from RPC: %s", header.BaseFee)
	}

	gasTipCap, err := b.client.SuggestGasTipCap(ctx)
	if err != nil {
		return nil, err
	}

	if gasTipCap == nil || gasTipCap.Sign() < 0 {
		return nil, fmt.Errorf("invalid gas tip cap from RPC: %v", gasTipCap)
	}

	// gasFeeCap = baseFee * 2 + gasTipCap
	gasFeeCap := new(big.Int).Mul(header.BaseFee, big.NewInt(eip1559BaseFeeMultiplier))
	gasFeeCap.Add(gasFeeCap, gasTipCap)

	// On zero-base-fee networks where SuggestGasTipCap also returns 0, check SuggestGasPrice
	// in case the node enforces a minimum gas price floor.
	if gasFeeCap.Sign() == 0 {
		if gasPrice, gpErr := b.client.SuggestGasPrice(ctx); gpErr == nil && gasPrice != nil && gasPrice.Sign() > 0 {
			gasFeeCap = gasPrice
		}
	}

	if b.maxGasPrice != nil && b.maxGasPrice.Sign() > 0 {
		if gasFeeCap.Cmp(b.maxGasPrice) > 0 || gasTipCap.Cmp(b.maxGasPrice) > 0 {
			return nil, fmt.Errorf("%w: dynamic gas fee cap %s wei (tip %s wei) exceeds max %s wei", ErrGasPriceTooHigh, gasFeeCap, gasTipCap, b.maxGasPrice)
		}
	}

	return types.NewTx(&types.DynamicFeeTx{
		ChainID:   b.signer.ChainID(),
		Nonce:     nonce,
		GasTipCap: gasTipCap,
		GasFeeCap: gasFeeCap,
		Gas:       gasLimit,
		To:        to,
		Value:     value,
	}), nil
}

func (b *TxBuild) buildLegacyTx(ctx context.Context, to *common.Address, value *big.Int, gasLimit uint64, nonce uint64) (*types.Transaction, error) {
	gasPrice, err := b.client.SuggestGasPrice(ctx)
	if err != nil {
		return nil, err
	}

	if gasPrice == nil || gasPrice.Sign() < 0 {
		return nil, fmt.Errorf("invalid gas price from RPC: %v", gasPrice)
	}

	if b.maxGasPrice != nil && b.maxGasPrice.Sign() > 0 && gasPrice.Cmp(b.maxGasPrice) > 0 {
		return nil, fmt.Errorf("%w: legacy gas price %s wei exceeds max %s wei", ErrGasPriceTooHigh, gasPrice, b.maxGasPrice)
	}

	return types.NewTx(&types.LegacyTx{
		Nonce:    nonce,
		GasPrice: gasPrice,
		Gas:      gasLimit,
		To:       to,
		Value:    value,
	}), nil
}

func (b *TxBuild) refreshNonce(ctx context.Context) error {
	nonce, err := b.client.PendingNonceAt(ctx, b.Sender())
	if err != nil {
		log.WithFields(log.Fields{
			"address": b.Sender(),
			"error":   err,
		}).Error("Failed to refresh account nonce")
		return err
	}

	b.nonce = nonce

	log.WithField("nonce", nonce).Info("Nonce refreshed successfully")

	return nil
}

func checkEIP1559Support(ctx context.Context, client ethTransactor) (bool, error) {
	header, err := client.HeaderByNumber(ctx, nil)
	if err != nil {
		return false, err
	}

	return header.BaseFee != nil, nil
}

func isNonceError(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "nonce") || strings.Contains(msg, "replacement transaction underpriced")
}

func isAlreadyKnownError(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "already known") || strings.Contains(msg, "known transaction")
}

func isDefiniteRejectionError(err error) bool {
	if err == nil {
		return false
	}

	var rpcErr rpc.Error
	if errors.As(err, &rpcErr) {
		return true
	}

	if isNonceError(err) {
		return true
	}

	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"insufficient funds",
		"intrinsic gas",
		"gas limit",
		"max fee per gas less than block base fee",
		"transaction underpriced",
		"oversized data",
		"invalid sender",
		"chain id",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}

	return false
}

// newRPCHTTPClient returns an HTTP client tuned for JSON-RPC inside Docker containers:
//   - Fast IPv6 -> IPv4 Happy Eyeballs fallback (200ms) when container IPv6 is unroutable
//   - HTTP/1.1 keep-alive with short IdleConnTimeout (25s) to avoid writing to silently
//     dropped NAT/reverse-proxy HTTP/2 streams after idle periods
func newRPCHTTPClient(rpcTimeout time.Duration) *http.Client {
	headerTimeout := max(rpcTimeout, DefaultRPCTimeout)
	dialer := &net.Dialer{
		Timeout:       rpcDialTimeout,
		KeepAlive:     rpcTCPKeepAlive,
		FallbackDelay: rpcDualStackFallbackDelay,
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		MaxIdleConns:          rpcMaxIdleConns,
		MaxIdleConnsPerHost:   rpcMaxIdleConnsPerHost,
		IdleConnTimeout:       rpcIdleConnTimeout,
		TLSHandshakeTimeout:   rpcTLSHandshakeTimeout,
		ResponseHeaderTimeout: headerTimeout,
		ExpectContinueTimeout: rpcExpectContinueTimeout,
	}

	return &http.Client{Transport: transport}
}
