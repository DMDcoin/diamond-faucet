package chain

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsValidAddress(t *testing.T) {
	type args struct {
		address     string
		checksummed bool
	}
	tests := []struct {
		name string
		args args
		want bool
	}{
		{name: "valid address", args: args{address: "0xab5801a7d398351b8be11c439e05c5b3259aec9b", checksummed: false}, want: true},
		{name: "invalid address", args: args{address: "invalid address", checksummed: false}, want: false},
		{name: "address without 0x", args: args{address: "ab5801a7d398351b8be11c439e05c5b3259aec9b", checksummed: false}, want: true},
		{name: "valid checksum address", args: args{address: "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B", checksummed: true}, want: true},
		{name: "invalid checksum address", args: args{address: "0xab5801a7d398351b8be11c439e05c5b3259aec9b", checksummed: true}, want: false},
		{name: "checksum address without 0x", args: args{address: "Ab5801a7D398351b8bE11C439e05C5B3259aeC9B", checksummed: true}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsValidAddress(tt.args.address, tt.args.checksummed); got != tt.want {
				t.Errorf("IsValidAddress() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseAndFormatEther(t *testing.T) {
	const sampleMilliEther = "0.001"
	tests := []struct {
		name      string
		amount    string
		wantWei   string
		formatted string
	}{
		{name: "zero", amount: "0", wantWei: "0", formatted: "0"},
		{name: "0.001 ether", amount: sampleMilliEther, wantWei: "1000000000000000", formatted: sampleMilliEther},
		{name: "0.01 ether", amount: "0.01", wantWei: "10000000000000000", formatted: "0.01"},
		{name: "leading dot .5", amount: ".5", wantWei: "500000000000000000", formatted: "0.5"},
		{name: "trailing dot 5.", amount: "5.", wantWei: "5000000000000000000", formatted: "5"},
		{name: "1 ether", amount: "1", wantWei: "1000000000000000000", formatted: "1"},
		{name: "single wei (18 decimals)", amount: "0.000000000000000001", wantWei: "1", formatted: "0.000000000000000001"},
		{name: "full 18-digit precision", amount: "123456789.987654321123456789", wantWei: "123456789987654321123456789", formatted: "123456789.987654321123456789"},
		{name: "trailing zeros beyond 18 decimals allowed", amount: "0.001000000000000000000", wantWei: "1000000000000000", formatted: sampleMilliEther},
		{name: "negative amount", amount: "-2.5", wantWei: "-2500000000000000000", formatted: "-2.5"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseEther(tt.amount)
			require.NoError(t, err)
			want, ok := new(big.Int).SetString(tt.wantWei, 10)
			require.True(t, ok)
			require.Equal(t, 0, got.Cmp(want), "ParseEther(%q) = %s, want %s", tt.amount, got, want)
			require.Equal(t, tt.formatted, FormatEther(got))
		})
	}

	invalid := []string{"", "   ", ".", "+", "-", "1.2.3", "abc", "1e18", "0.0000000000000000001"}
	for _, bad := range invalid {
		_, err := ParseEther(bad)
		require.Error(t, err, "expected ParseEther(%q) to fail", bad)
	}
}

func TestParseGweiAndWeiToEther(t *testing.T) {
	gwei, err := ParseGwei("25.5")
	require.NoError(t, err)
	require.Equal(t, big.NewInt(25_500_000_000), gwei)

	_, err = ParseGwei("0.0000000001") // 10 decimals > 9 Gwei decimals
	require.Error(t, err)

	require.Equal(t, "42.5", WeiToEther(MustParseEther("42.5")))
	require.Equal(t, "1.123456", WeiToEther(MustParseEther("1.123456999")))
	require.Equal(t, "0", WeiToEther(big.NewInt(500)))
	require.Equal(t, "0", WeiToEther(nil))
}
