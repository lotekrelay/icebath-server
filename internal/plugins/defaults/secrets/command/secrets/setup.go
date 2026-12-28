package secrets

import (
	"context"

	commandconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
)

// Asks returns the command, the one thing the store cannot do without.
func (source) Asks() []secrets.Ask {
	return []secrets.Ask{{Key: commandconfig.Command, Need: true}}
}

// Offer lists nothing, since people write the command themselves. It does not run the command.
func (source) Offer(context.Context, secrets.Fetch, map[string]string) (map[string]secrets.Offer, error) {
	return nil, nil
}

// Settle runs the entered or saved command, and says to save it when it works.
func (source) Settle(ctx context.Context, f secrets.Fetch, values map[string]string) (secrets.Settled, error) {
	written := secrets.Chosen(f.Config, values, commandconfig.Command)
	if written == "" {
		return secrets.Settled{}, &secrets.Unusable{Text: "Enter a command that asks nothing and prints NAME=value lines."}
	}
	result := load(ctx, f, secrets.Expand(f.Config, written))
	if !result.OK() {
		return secrets.Settled{Refusal: &secrets.Refusal{Text: result.Error, Kind: result.Kind}}, nil
	}
	return secrets.Settled{Settings: []secrets.Saved{{Key: commandconfig.Command, Value: written}}, Loaded: result.Secrets,
		Warnings: result.Warnings}, nil
}
