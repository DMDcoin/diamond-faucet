package faucet

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/DMDcoin/diamond-faucet/internal/chain"
)

const (
	senderAddr = "0x1111111111111111111111111111111111111111"
	addrA      = "0xd8dA6BF26964aF9D7eEd9e03E53415D37aA96045"
	addrB      = "0x0000000000000000000000000000000000000002"
	testIP10   = "192.0.2.10"
)

type stubChain struct {
	sender       common.Address
	senderBal    *big.Int
	recipientBal map[common.Address]*big.Int
	transferFn   func(ctx context.Context, to string, value *big.Int) (common.Hash, error)
}

func newStubChain() *stubChain {
	return &stubChain{
		sender:       common.HexToAddress(senderAddr),
		senderBal:    chain.MustParseEther("100"),
		recipientBal: make(map[common.Address]*big.Int),
		transferFn: func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
			return common.HexToHash("0xabc123"), nil
		},
	}
}

func (s *stubChain) Sender() common.Address { return s.sender }

func (s *stubChain) Transfer(ctx context.Context, to string, value *big.Int) (common.Hash, error) {
	return s.transferFn(ctx, to, value)
}

func (s *stubChain) BalanceAt(_ context.Context, address common.Address) (*big.Int, error) {
	if bal, ok := s.recipientBal[address]; ok {
		return new(big.Int).Set(bal), nil
	}
	return big.NewInt(0), nil
}

func (s *stubChain) SenderBalance(_ context.Context) (*big.Int, error) {
	return new(big.Int).Set(s.senderBal), nil
}

func TestCrossChannelCooldownAndAuditHistory(t *testing.T) {
	dir := t.TempDir()
	sc := newStubChain()
	svc, err := NewService(sc, Config{
		Network:         "DMD Testnet",
		Symbol:          "tDMD",
		Payout:          chain.MustParseEther("0.001"),
		IntervalMinutes: 1440,
		DataDir:         dir,
		ExplorerURL:     "https://explorer.example.com/",
		Testnet:         true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	svc.Store().SetClock(func() time.Time { return now })

	// Web claim succeeds and records audit entry.
	res, err := svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceWeb,
		Subject:     testIP10,
		SubjectKeys: []string{IPKey(testIP10)},
	})
	require.NoError(t, err)
	require.Equal(t, "https://explorer.example.com/tx/"+res.TxHash, res.ExplorerURL)

	// Same wallet claiming via Discord is blocked by shared address cooldown!
	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceDiscord,
		Subject:     "123456789012345678",
		SubjectKeys: []string{DiscordUserKey("123456789012345678")},
	})
	var cdErr *CooldownError
	require.ErrorAs(t, err, &cdErr)
	require.Equal(t, 24*time.Hour, cdErr.RetryAfter)

	// Different wallet from Discord succeeds, then blocks that Discord user for another wallet.
	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrB,
		Source:      SourceDiscord,
		Subject:     "123456789012345678",
		SubjectKeys: []string{DiscordUserKey("123456789012345678")},
	})
	require.NoError(t, err)

	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     "0x0000000000000000000000000000000000000003",
		Source:      SourceDiscord,
		Subject:     "123456789012345678",
		SubjectKeys: []string{DiscordUserKey("123456789012345678")},
	})
	require.ErrorAs(t, err, &cdErr)

	status, err := svc.Status(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(2), status.TotalClaims)
	require.Equal(t, "100", status.Balance)
}

func TestPanicInTransferReleasesReservation(t *testing.T) {
	sc := newStubChain()
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		panic("unexpected rpc panic")
	}

	svc, err := NewService(sc, Config{
		Symbol:          "DMD",
		Payout:          chain.MustParseEther("1"),
		IntervalMinutes: 60,
		DataDir:         t.TempDir(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	require.Panics(t, func() {
		_, _ = svc.Claim(context.Background(), ClaimInput{
			Address:     addrA,
			Source:      SourceWeb,
			SubjectKeys: []string{IPKey("198.51.100.1")},
		})
	})

	// Reservation must have been released despite panic.
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		return common.HexToHash("0x1234"), nil
	}
	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceWeb,
		SubjectKeys: []string{IPKey("198.51.100.1")},
	})
	require.NoError(t, err)
}

func TestValidationAndMaxBalanceGuards(t *testing.T) {
	sc := newStubChain()
	sc.recipientBal[common.HexToAddress(addrA)] = chain.MustParseEther("5")

	svc, err := NewService(sc, Config{
		Symbol:     "DMD",
		Payout:     chain.MustParseEther("0.1"),
		MaxBalance: chain.MustParseEther("2"),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	// Zero address blocked
	_, err = svc.Claim(context.Background(), ClaimInput{Address: "0x0000000000000000000000000000000000000000"})
	require.ErrorIs(t, err, ErrForbiddenAddress)

	// Self address blocked
	_, err = svc.Claim(context.Background(), ClaimInput{Address: senderAddr})
	require.ErrorIs(t, err, ErrForbiddenAddress)

	// Recipient over max balance cap blocked
	_, err = svc.Claim(context.Background(), ClaimInput{Address: addrA})
	var capErr *BalanceCapError
	require.ErrorAs(t, err, &capErr)

	// Recipient under cap allowed
	_, err = svc.Claim(context.Background(), ClaimInput{Address: addrB})
	require.NoError(t, err)
}

func TestIPNormalizationAndXFF(t *testing.T) {
	// Two addresses in the same IPv6 /64 map to the same key.
	require.Equal(t,
		NormalizeIPKey("2001:db8:abcd:1234::1"),
		NormalizeIPKey("2001:db8:abcd:1234:ffff:eeee:dddd:cccc"),
	)
	// IPv4-mapped IPv6 normalizes to IPv4.
	require.Equal(t, "192.0.2.5", NormalizeIPKey("::ffff:192.0.2.5"))

	// If fewer proxies than proxyCount are in X-Forwarded-For, ignore forged header.
	require.Equal(t, "10.0.0.2", ExtractClientIP(2, "10.0.0.2:4321", "203.0.113.9"))
	require.Equal(t, "198.51.100.7", ExtractClientIP(2, "10.0.0.2:4321", "203.0.113.9, 198.51.100.7, 10.0.0.1"))

	// Multiple separate X-Forwarded-For header lines must be combined in wire order so a
	// client-supplied first header cannot shadow a proxy-appended second header.
	require.Equal(t, "203.0.113.9", ExtractClientIPFromHeaders(1, "10.0.0.2:4321", []string{"1.2.3.4", "203.0.113.9"}))
	require.Equal(t, "198.51.100.7", ExtractClientIPFromHeaders(2, "10.0.0.2:4321", []string{"1.2.3.4", "198.51.100.7, 10.0.0.1"}))
}

func TestConcurrentStoreReservationsAdmitSingleClaim(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	const workers = 16
	start := make(chan struct{})
	results := make(chan time.Duration, workers)
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		ip := fmt.Sprintf("192.0.2.%d", i+1)
		go func() {
			<-start
			_, wait, err := store.Reserve(context.Background(), []string{AddressKey(addrA), IPKey(ip)}, time.Hour)
			errs <- err
			results <- wait
		}()
	}
	close(start)

	admitted := 0
	for i := 0; i < workers; i++ {
		require.NoError(t, <-errs)
		if <-results == 0 {
			admitted++
		}
	}
	require.Equal(t, 1, admitted)
}

func TestStoreRequiredOnlyWhenIntervalEnabled(t *testing.T) {
	regularFile := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(regularFile, nil, 0600))

	_, err := NewService(newStubChain(), Config{Payout: chain.MustParseEther("1"), IntervalMinutes: 60, DataDir: regularFile})
	require.Error(t, err)

	svc, err := NewService(newStubChain(), Config{Payout: chain.MustParseEther("1"), IntervalMinutes: 0, DataDir: regularFile})
	require.NoError(t, err)
	require.NoError(t, svc.Close())
}

func TestFailedClaimWithCancelledContextStillReleasesCooldown(t *testing.T) {
	sc := newStubChain()
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		return common.Hash{}, errors.New("rpc timeout")
	}

	svc, err := NewService(sc, Config{Payout: chain.MustParseEther("1"), IntervalMinutes: 60, DataDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	ctx, cancel := context.WithCancel(context.Background())
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		cancel()
		return common.Hash{}, context.Canceled
	}
	_, err = svc.Claim(ctx, ClaimInput{Address: addrA, SubjectKeys: []string{IPKey("192.0.2.1")}})
	require.Error(t, err)

	// Subsequent claim with fresh context must not be stuck on cooldown.
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		return common.HexToHash("0x99"), nil
	}
	_, err = svc.Claim(context.Background(), ClaimInput{Address: addrA, SubjectKeys: []string{IPKey("192.0.2.1")}})
	require.NoError(t, err)
}

func TestUncertainBroadcastRetainsCooldownReservation(t *testing.T) {
	sc := newStubChain()
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		return common.Hash{}, fmt.Errorf("%w: connection lost after send", chain.ErrBroadcastUncertain)
	}

	svc, err := NewService(sc, Config{Payout: chain.MustParseEther("1"), IntervalMinutes: 60, DataDir: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceWeb,
		Subject:     "192.0.2.55",
		SubjectKeys: []string{IPKey("192.0.2.55")},
	})
	require.ErrorIs(t, err, ErrTransferFailed)

	// Immediate retry must be blocked by retained cooldown to prevent duplicate payout.
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		return common.HexToHash("0x9999"), nil
	}
	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceWeb,
		Subject:     "192.0.2.55",
		SubjectKeys: []string{IPKey("192.0.2.55")},
	})
	var cdErr *CooldownError
	require.ErrorAs(t, err, &cdErr)
}

func TestSameClaimantCooldownRecoversTxHashAndSkipsDuplicateBalanceCheck(t *testing.T) {
	sc := newStubChain()
	balanceLookups := 0
	expectedTx := common.HexToHash("0xfeedbeef")
	sc.transferFn = func(_ context.Context, _ string, _ *big.Int) (common.Hash, error) {
		return expectedTx, nil
	}

	countingChain := &balanceCountingChain{stubChain: sc, count: &balanceLookups}
	svc, err := NewService(countingChain, Config{
		Payout:          chain.MustParseEther("0.001"),
		MaxBalance:      chain.MustParseEther("5"),
		IntervalMinutes: 60,
		DataDir:         t.TempDir(),
		ExplorerURL:     "https://explorer.bit.diamonds",
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, svc.Close()) })

	_, err = svc.CheckPreClaimForSubject(context.Background(), addrA, SourceWeb, testIP10, IPKey(testIP10))
	require.NoError(t, err)
	require.Equal(t, 1, balanceLookups)

	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:        addrA,
		Source:         SourceWeb,
		Subject:        testIP10,
		SubjectKeys:    []string{IPKey(testIP10)},
		BalanceChecked: true,
	})
	require.NoError(t, err)
	require.Equal(t, 1, balanceLookups, "Claim must skip duplicate BalanceAt RPC call when BalanceChecked is true")

	// Same claimant retrying receives their previous txHash on CooldownError.
	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceWeb,
		Subject:     testIP10,
		SubjectKeys: []string{IPKey(testIP10)},
	})
	var sameUserErr *CooldownError
	require.ErrorAs(t, err, &sameUserErr)
	require.Equal(t, expectedTx.Hex(), sameUserErr.TxHash)
	require.Equal(t, "https://explorer.bit.diamonds/tx/"+expectedTx.Hex(), sameUserErr.ExplorerURL)

	// A different caller IP hitting addressA's cooldown does NOT receive the first caller's txHash.
	_, err = svc.Claim(context.Background(), ClaimInput{
		Address:     addrA,
		Source:      SourceWeb,
		Subject:     "198.51.100.20",
		SubjectKeys: []string{IPKey("198.51.100.20")},
	})
	var otherUserErr *CooldownError
	require.ErrorAs(t, err, &otherUserErr)
	require.Empty(t, otherUserErr.TxHash)
}

type balanceCountingChain struct {
	*stubChain
	count *int
}

func (b *balanceCountingChain) BalanceAt(ctx context.Context, address common.Address) (*big.Int, error) {
	*b.count++
	return b.stubChain.BalanceAt(ctx, address)
}
