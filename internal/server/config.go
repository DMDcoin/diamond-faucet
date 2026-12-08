package server

import (
	"math/big"
	"time"
)

type Config struct {
	Network            string
	Symbol             string
	HTTPPort           int
	Interval           int
	DataDir            string
	Payout             *big.Int
	MaxBalance         *big.Int
	ProxyCount         int
	ClaimTimeout       time.Duration
	TurnstileSiteKey   string
	TurnstileSecret    string
	TurnstileHostnames string
	ExplorerURL        string
	Testnet            bool
	ENSEnabled         bool
	BotSecret          string
}
