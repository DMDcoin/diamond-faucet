package main

import (
	"github.com/DMDcoin/diamond-faucet/cmd"
)

//go:generate pnpm run build
func main() {
	cmd.Execute()
}
