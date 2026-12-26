package main

import (
	"github.com/saucesteals/shop/internal/cli"
	"github.com/saucesteals/shop/provider/rakuten"

	// Register the remaining providers via init().
	_ "github.com/saucesteals/shop/provider/amazon"
	_ "github.com/saucesteals/shop/provider/facebook"
)

func init() {
	// Route Rakuten password logins through the pure-HTTP Omni login flow
	// (auth_omni.go) with the built-in r10-challenger PoW solver, persisting
	// the OSSO/OSAT SSO cookies captured along the way for silent checkout.
	// Embedders keep the headless default until they register their own
	// provider via rakuten.SetDefaultChallengeProvider or Store.SetChallengeProvider.
	rakuten.SetDefaultChallengeProvider(rakuten.NewPowChallengeProvider())
}

func main() {
	cli.Execute()
}
