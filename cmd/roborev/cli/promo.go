package cli

import (
	"os"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/promo"
)

// ShowPromo prints the one-time Kenn app notice after a command that set up or
// started the daemon. A configuration that cannot be read skips it.
func ShowPromo() {
	if cfg, err := config.LoadGlobal(); err == nil {
		promo.Show(config.DataDir(), cfg.DisablePromo, os.Stdout, os.Stderr)
	}
}
