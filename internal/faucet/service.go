package faucet

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	log "github.com/sirupsen/logrus"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
)

const (
	// SourceWeb identifies claims initiated via the public web UI.
	SourceWeb = "web"
	// SourceDiscord identifies claims initiated via the Discord bot internal API.
	SourceDiscord = "discord"

	// DefaultTransferTimeout bounds a single payout transaction submission in Service.Claim.
	DefaultTransferTimeout  = 25 * time.Second
	statusCheckTimeout      = 15 * time.Second
	healthCheckTimeout      = 10 * time.Second
	recipientBalanceTimeout = 10 * time.Second
	cooldownTxLookupTimeout = 2 * time.Second
	senderBalanceCacheTTL   = time.Minute

	logFieldAddress = "address"
)

var (
	ErrInvalidAddress   = errors.New("invalid address")
	ErrForbiddenAddress = errors.New("address is not eligible for faucet payouts")
	ErrStoreUnavailable = errors.New("cooldown store unavailable")
	ErrTransferFailed   = errors.New("transaction failed")
)

type CooldownError struct {
	RetryAfter  time.Duration
	TxHash      string
	ExplorerURL string
}

func (e *CooldownError) Error() string {
	return fmt.Sprintf("You have exceeded the rate limit. Please wait %s before you try again", e.RetryAfter.Round(time.Second))
}

type BalanceCapError struct {
	MaxBalance string
	Symbol     string
}

func (e *BalanceCapError) Error() string {
	return fmt.Sprintf("Recipient balance already meets or exceeds %s %s", e.MaxBalance, e.Symbol)
}

type ChainClient interface {
	Sender() common.Address
	Transfer(ctx context.Context, to string, value *big.Int) (common.Hash, error)
	BalanceAt(ctx context.Context, address common.Address) (*big.Int, error)
	SenderBalance(ctx context.Context) (*big.Int, error)
}

type Config struct {
	Network         string
	Symbol          string
	Payout          *big.Int
	MaxBalance      *big.Int
	IntervalMinutes int
	DataDir         string
	ExplorerURL     string
	Testnet         bool
	ENSEnabled      bool
	TransferTimeout time.Duration
}

type Service struct {
	chain         ChainClient
	cfg           Config
	payoutWei     *big.Int
	maxBalanceWei *big.Int
	cooldown      time.Duration
	store         *Store

	balMu        sync.Mutex
	cachedBalWei *big.Int
	balFetchedAt time.Time
}

type ClaimInput struct {
	Address        string
	Source         string
	Subject        string
	SubjectKeys    []string
	BalanceChecked bool
}

type ClaimResult struct {
	Address     string
	TxHash      string
	ExplorerURL string
	Amount      string
	Symbol      string
}

type Info struct {
	Account         string
	Network         string
	Symbol          string
	Payout          string
	CooldownMinutes int
	ExplorerURL     string
	Testnet         bool
	ENSEnabled      bool
}

type Status struct {
	Info
	BalanceWei  string
	Balance     string
	TotalClaims int64
}

func AddressKey(checksumAddr string) string {
	return "address/" + checksumAddr
}

func IPKey(rawIP string) string {
	return "ip/" + NormalizeIPKey(rawIP)
}

func DiscordUserKey(userID string) string {
	return "discord/" + strings.TrimSpace(userID)
}

func NewService(chainClient ChainClient, cfg Config) (*Service, error) {
	if int64(cfg.IntervalMinutes) > math.MaxInt64/int64(time.Minute) {
		return nil, fmt.Errorf("cooldown interval exceeds the supported duration: %d minutes", cfg.IntervalMinutes)
	}

	if cfg.Payout == nil || cfg.Payout.Sign() <= 0 {
		return nil, fmt.Errorf("faucet payout must be positive: %v", cfg.Payout)
	}

	if cfg.MaxBalance != nil && cfg.MaxBalance.Sign() < 0 {
		return nil, fmt.Errorf("faucet max balance cannot be negative: %v", cfg.MaxBalance)
	}

	payoutCopy := new(big.Int).Set(cfg.Payout)
	cfg.Payout = payoutCopy

	var maxBalCopy *big.Int
	if cfg.MaxBalance != nil && cfg.MaxBalance.Sign() > 0 {
		maxBalCopy = new(big.Int).Set(cfg.MaxBalance)
	}
	cfg.MaxBalance = maxBalCopy

	s := &Service{
		chain:         chainClient,
		cfg:           cfg,
		payoutWei:     payoutCopy,
		maxBalanceWei: maxBalCopy,
	}

	if cfg.IntervalMinutes > 0 {
		s.cooldown = time.Duration(cfg.IntervalMinutes) * time.Minute
		store, err := OpenStore(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("open sqlite store %q: %w", cfg.DataDir, err)
		}

		s.store = store
	}

	return s, nil
}

func (s *Service) Store() *Store {
	return s.store
}

func (s *Service) Close() error {
	if s.store != nil {
		return s.store.Close()
	}

	return nil
}

func (s *Service) ValidateAddress(raw string) (common.Address, error) {
	trimmed := strings.TrimSpace(raw)
	if !chain.IsValidAddress(trimmed, false) {
		return common.Address{}, ErrInvalidAddress
	}

	addr := common.HexToAddress(trimmed)
	if addr == (common.Address{}) {
		return common.Address{}, fmt.Errorf("%w: zero address is not allowed", ErrForbiddenAddress)
	}

	if s.chain != nil && addr == s.chain.Sender() {
		return common.Address{}, fmt.Errorf("%w: faucet sender address cannot claim", ErrForbiddenAddress)
	}

	return addr, nil
}

func (s *Service) CheckPreClaim(ctx context.Context, rawAddress string, subjectKeys ...string) (common.Address, error) {
	return s.CheckPreClaimForSubject(ctx, rawAddress, "", "", subjectKeys...)
}

func (s *Service) CheckPreClaimForSubject(ctx context.Context, rawAddress, source, subject string, subjectKeys ...string) (common.Address, error) {
	addr, err := s.ValidateAddress(rawAddress)
	if err != nil {
		return common.Address{}, err
	}

	keys := append([]string{AddressKey(addr.Hex())}, subjectKeys...)
	if s.store != nil && s.cooldown > 0 {
		wait, err := s.store.Remaining(ctx, keys)
		if err != nil {
			return common.Address{}, fmt.Errorf("%w: %v", ErrStoreUnavailable, err)
		}

		if wait > 0 {
			return common.Address{}, s.newCooldownError(ctx, wait, addr.Hex(), source, subject)
		}
	}

	if err := s.checkRecipientBalance(ctx, addr); err != nil {
		return common.Address{}, err
	}

	return addr, nil
}

func (s *Service) Claim(ctx context.Context, input ClaimInput) (*ClaimResult, error) {
	addr, err := s.ValidateAddress(input.Address)
	if err != nil {
		return nil, err
	}

	keys := append([]string{AddressKey(addr.Hex())}, input.SubjectKeys...)

	if s.store != nil && s.cooldown > 0 {
		wait, err := s.store.Remaining(ctx, keys)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStoreUnavailable, err)
		}

		if wait > 0 {
			return nil, s.newCooldownError(ctx, wait, addr.Hex(), input.Source, input.Subject)
		}
	}

	if !input.BalanceChecked {
		if err := s.checkRecipientBalance(ctx, addr); err != nil {
			return nil, err
		}
	}

	var reservation Reservation
	hasReservation := false
	if s.store != nil && s.cooldown > 0 {
		var wait time.Duration
		reservation, wait, err = s.store.Reserve(ctx, keys, s.cooldown)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStoreUnavailable, err)
		}

		if wait > 0 {
			return nil, s.newCooldownError(ctx, wait, addr.Hex(), input.Source, input.Subject)
		}

		hasReservation = true
	}

	keepReservation := false
	if hasReservation {
		defer func() {
			if !keepReservation {
				if relErr := s.store.Release(ctx, reservation); relErr != nil {
					log.WithError(relErr).Error("Failed to release cooldown reservation")
				}
			}
		}()
	}

	transferTimeout := s.cfg.TransferTimeout
	if transferTimeout <= 0 {
		transferTimeout = DefaultTransferTimeout
	}
	txCtx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()

	txHash, err := s.chain.Transfer(txCtx, addr.Hex(), new(big.Int).Set(s.payoutWei))
	if err != nil {
		entry := log.WithFields(log.Fields{
			"error":         err,
			logFieldAddress: addr.Hex(),
			"source":        input.Source,
		})

		if errors.Is(err, chain.ErrBroadcastUncertain) {
			keepReservation = true
			entry.Warn("Retaining cooldown reservation after uncertain transaction broadcast")
		} else {
			entry.Error("Failed to send faucet transaction")
		}

		return nil, fmt.Errorf("%w: %v", ErrTransferFailed, err)
	}

	keepReservation = true

	if s.store != nil {
		source := input.Source
		if source == "" {
			source = "unknown"
		}

		if recErr := s.store.RecordClaim(ctx, ClaimRecord{
			TxHash:    txHash.Hex(),
			Address:   addr.Hex(),
			AmountWei: s.payoutWei.String(),
			Source:    source,
			Subject:   input.Subject,
		}); recErr != nil {
			log.WithError(recErr).Warn("Failed to record claim audit entry")
		}
	}

	log.WithFields(log.Fields{
		"txHash":        txHash.Hex(),
		logFieldAddress: addr.Hex(),
		"source":        input.Source,
		"subject":       input.Subject,
	}).Info("Faucet payout sent successfully")

	return &ClaimResult{
		Address:     addr.Hex(),
		TxHash:      txHash.Hex(),
		ExplorerURL: s.TxExplorerURL(txHash.Hex()),
		Amount:      s.PayoutString(),
		Symbol:      s.cfg.Symbol,
	}, nil
}

func (s *Service) Info() Info {
	var account string

	if s.chain != nil {
		account = s.chain.Sender().Hex()
	}

	return Info{
		Account:         account,
		Network:         s.cfg.Network,
		Symbol:          s.cfg.Symbol,
		Payout:          s.PayoutString(),
		CooldownMinutes: s.cfg.IntervalMinutes,
		ExplorerURL:     strings.TrimRight(s.cfg.ExplorerURL, "/"),
		Testnet:         s.cfg.Testnet,
		ENSEnabled:      s.cfg.ENSEnabled,
	}
}

func (s *Service) Status(ctx context.Context) (*Status, error) {
	statusCtx, cancel := context.WithTimeout(ctx, statusCheckTimeout)
	defer cancel()

	if s.store != nil {
		if err := s.store.Ping(statusCtx); err != nil {
			return nil, fmt.Errorf("database unhealthy: %w", err)
		}
	}

	balWei, err := s.senderBalanceCached(statusCtx, senderBalanceCacheTTL)
	if err != nil {
		log.WithError(err).Warn("Unable to refresh sender wallet balance from RPC; using fallback")
	}

	var totalClaims int64
	if s.store != nil {
		totalClaims, _ = s.store.CountClaims(statusCtx)
	}

	balWeiStr := "0"
	balStr := "unavailable"
	if balWei != nil {
		balWeiStr = balWei.String()
		balStr = chain.WeiToEther(balWei)
	}

	return &Status{
		Info:        s.Info(),
		BalanceWei:  balWeiStr,
		Balance:     balStr,
		TotalClaims: totalClaims,
	}, nil
}

// Health verifies local service and SQLite readiness (<1ms) so container liveness probes
// do not spam or fail on transient upstream RPC spikes. Pass checkRPC=true (e.g. /healthz?rpc=1)
// to perform an active upstream RPC check.
func (s *Service) Health(ctx context.Context, checkRPC bool) (*Status, error) {
	healthCtx, cancel := context.WithTimeout(ctx, healthCheckTimeout)
	defer cancel()

	if s.store != nil {
		if err := s.store.Ping(healthCtx); err != nil {
			return nil, fmt.Errorf("database unhealthy: %w", err)
		}
	}

	if checkRPC {
		balWei, err := s.senderBalanceCached(healthCtx, 0)
		if err != nil {
			return nil, fmt.Errorf("rpc unhealthy: %w", err)
		}

		return &Status{
			Info:       s.Info(),
			BalanceWei: balWei.String(),
			Balance:    chain.WeiToEther(balWei),
		}, nil
	}

	st := &Status{Info: s.Info()}
	s.balMu.Lock()

	if s.cachedBalWei != nil {
		st.BalanceWei = s.cachedBalWei.String()
		st.Balance = chain.WeiToEther(s.cachedBalWei)
	}

	s.balMu.Unlock()

	return st, nil
}

func (s *Service) senderBalanceCached(ctx context.Context, maxAge time.Duration) (*big.Int, error) {
	s.balMu.Lock()
	if maxAge > 0 && s.cachedBalWei != nil && time.Since(s.balFetchedAt) < maxAge {
		cached := new(big.Int).Set(s.cachedBalWei)
		s.balMu.Unlock()

		return cached, nil
	}
	stale := s.cachedBalWei
	s.balMu.Unlock()

	balWei, err := s.chain.SenderBalance(ctx)
	if err != nil {
		if stale != nil {
			return new(big.Int).Set(stale), err
		}

		return nil, err
	}

	s.balMu.Lock()
	s.cachedBalWei = new(big.Int).Set(balWei)
	s.balFetchedAt = time.Now()
	s.balMu.Unlock()

	return balWei, nil
}

func (s *Service) PayoutString() string {
	return chain.FormatEther(s.payoutWei)
}

func (s *Service) TxExplorerURL(txHash string) string {
	base := strings.TrimRight(strings.TrimSpace(s.cfg.ExplorerURL), "/")
	if base == "" || txHash == "" {
		return ""
	}

	return base + "/tx/" + txHash
}

func (s *Service) newCooldownError(ctx context.Context, wait time.Duration, checksumAddr, source, subject string) *CooldownError {
	cdErr := &CooldownError{RetryAfter: wait}
	if s.store == nil || s.cooldown <= 0 || source == "" || subject == "" {
		return cdErr
	}

	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cooldownTxLookupTimeout)
	defer cancel()

	s.store.mu.Lock()
	now := s.store.now()
	s.store.mu.Unlock()

	if txHash, err := s.store.LatestClaimTx(lookupCtx, checksumAddr, source, subject, now.Add(-s.cooldown)); err == nil && txHash != "" {
		cdErr.TxHash = txHash
		cdErr.ExplorerURL = s.TxExplorerURL(txHash)
	}

	return cdErr
}

func (s *Service) checkRecipientBalance(ctx context.Context, addr common.Address) error {
	if s.maxBalanceWei == nil || s.maxBalanceWei.Sign() <= 0 {
		return nil
	}

	balCtx, cancel := context.WithTimeout(ctx, recipientBalanceTimeout)
	defer cancel()

	bal, err := s.chain.BalanceAt(balCtx, addr)
	if err != nil {
		log.WithFields(log.Fields{
			logFieldAddress: addr.Hex(),
			"error":         err,
		}).Error("Failed to query recipient balance")

		return fmt.Errorf("%w: unable to verify recipient balance", ErrTransferFailed)
	}

	if bal != nil && bal.Cmp(s.maxBalanceWei) >= 0 {
		return &BalanceCapError{
			MaxBalance: chain.FormatEther(s.maxBalanceWei),
			Symbol:     s.cfg.Symbol,
		}
	}

	return nil
}
