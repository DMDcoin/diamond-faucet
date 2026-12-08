package chain

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

const (
	// EtherDecimals is the number of decimal places in 1 Ether / DMD (10^18 wei).
	EtherDecimals = 18
	// GweiDecimals is the number of decimal places in 1 Gwei (10^9 wei).
	GweiDecimals = 9
	// DisplayEtherDecimals is the number of fractional digits retained by WeiToEther.
	DisplayEtherDecimals = 6
)

var weiPerDisplayUnit = new(big.Int).Exp(big.NewInt(10), big.NewInt(EtherDecimals-DisplayEtherDecimals), nil)

// ParseUnits converts a base-10 decimal string (e.g. "0.001", "100", ".5") into
// an exact integer scaled by 10^decimals without floating-point rounding.
func ParseUnits(raw string, decimals int) (*big.Int, error) {
	if decimals < 0 {
		return nil, fmt.Errorf("decimals cannot be negative: %d", decimals)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("amount cannot be empty")
	}

	neg := false
	switch s[0] {
	case '-':
		neg = true
		s = s[1:]
	case '+':
		s = s[1:]
	}

	if s == "" || s == "." {
		return nil, fmt.Errorf("invalid decimal amount %q", raw)
	}

	intPart, fracPart, hasDot := strings.Cut(s, ".")
	if hasDot && strings.Contains(fracPart, ".") {
		return nil, fmt.Errorf("invalid decimal amount %q", raw)
	}
	if !isASCIIUnsignedDigits(intPart) || !isASCIIUnsignedDigits(fracPart) {
		return nil, fmt.Errorf("invalid decimal amount %q", raw)
	}

	fracPart = strings.TrimRight(fracPart, "0")
	if len(fracPart) > decimals {
		return nil, fmt.Errorf("amount %q exceeds maximum %d decimal places", raw, decimals)
	}

	scaled := intPart + fracPart + strings.Repeat("0", decimals-len(fracPart))
	val, ok := new(big.Int).SetString(scaled, 10)
	if !ok {
		return nil, fmt.Errorf("invalid decimal amount %q", raw)
	}

	if neg && val.Sign() > 0 {
		val.Neg(val)
	}

	return val, nil
}

func isASCIIUnsignedDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// ParseEther parses a decimal Ether/DMD string into exact wei (18 decimals).
func ParseEther(amount string) (*big.Int, error) {
	return ParseUnits(amount, EtherDecimals)
}

// MustParseEther parses a decimal Ether/DMD string into wei or panics if invalid.
func MustParseEther(amount string) *big.Int {
	wei, err := ParseEther(amount)
	if err != nil {
		panic(err)
	}

	return wei
}

// ParseGwei parses a decimal Gwei string into exact wei (9 decimals).
func ParseGwei(amount string) (*big.Int, error) {
	return ParseUnits(amount, GweiDecimals)
}

// MustParseGwei parses a decimal Gwei string into wei or panics if invalid.
func MustParseGwei(amount string) *big.Int {
	wei, err := ParseGwei(amount)
	if err != nil {
		panic(err)
	}

	return wei
}

// FormatUnits formats a scaled big.Int into an exact base-10 decimal string
// with trailing fractional zeros stripped.
func FormatUnits(amount *big.Int, decimals int) string {
	if amount == nil || amount.Sign() == 0 {
		return "0"
	}

	sign := ""
	abs := amount
	if amount.Sign() < 0 {
		sign = "-"
		abs = new(big.Int).Abs(amount)
	}

	digits := abs.String()
	if decimals <= 0 {
		return sign + digits
	}

	if len(digits) <= decimals {
		frac := strings.Repeat("0", decimals-len(digits)) + digits
		frac = strings.TrimRight(frac, "0")
		if frac == "" {
			return "0"
		}

		return sign + "0." + frac
	}

	split := len(digits) - decimals
	intPart := digits[:split]
	fracPart := strings.TrimRight(digits[split:], "0")
	if fracPart == "" {
		return sign + intPart
	}

	return sign + intPart + "." + fracPart
}

// FormatEther formats a wei amount into an exact 18-decimal Ether/DMD string.
func FormatEther(wei *big.Int) string {
	return FormatUnits(wei, EtherDecimals)
}

// WeiToEther formats a positive wei balance for human display truncated to DisplayEtherDecimals decimal places.
func WeiToEther(wei *big.Int) string {
	if wei == nil || wei.Sign() <= 0 {
		return "0"
	}

	scaled := new(big.Int).Quo(wei, weiPerDisplayUnit)

	return FormatUnits(scaled, DisplayEtherDecimals)
}

func Has0xPrefix(str string) bool {
	return strings.HasPrefix(str, "0x")
}

func IsValidAddress(address string, checksummed bool) bool {
	if !common.IsHexAddress(address) {
		return false
	}

	return !checksummed || common.HexToAddress(address).Hex() == address
}
