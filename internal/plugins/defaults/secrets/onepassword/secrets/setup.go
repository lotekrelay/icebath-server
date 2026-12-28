package secrets

import (
	"cmp"
	"context"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
)

// What to do when op signs in with neither a token nor an account.
const (
	noAccounts  = "No 1Password accounts are known to op. Run op account add on the computer icebath runs on, or set up with a service account token."
	tokenRemedy = "Check the token at 1Password.com under Developer › Service accounts."
)

// uninstalled is the refusal for a check that needs op when op is not at pinned and not on PATH. pinned is the program path written in
// settings.
func uninstalled(pinned string) *secrets.Refusal {
	return &secrets.Refusal{Text: Missing(pinned), Kind: secrets.BinaryMissing, Remedy: InstallHint}
}

// unsigned is the refusal when op does not accept a sign-in. token says whether the sign-in used a token instead of an account.
func unsigned(token bool) *secrets.Refusal {
	if token {
		return &secrets.Refusal{Text: "1Password rejected the service account token.", Kind: secrets.AuthFailed, Remedy: tokenRemedy}
	}
	return &secrets.Refusal{Text: "op is not signed in to that account.", Kind: secrets.AuthFailed, Remedy: SignInHint}
}

// Verify signs op in with token, or with the saved token when token is empty, or else with the account op already has.
func (s *Store) Verify(ctx context.Context, f secrets.Fetch, token string) secrets.Verdict {
	cfg := f.Config
	pinned, shown := Pinned(cfg)
	op := Find(pinned, SearchPath(f.Env))
	if op == "" && token == "" {
		return secrets.Verdict{Skipped: Missing(shown), Remedy: InstallHint}
	}
	if op == "" {
		return secrets.Verdict{Refusal: uninstalled(shown)}
	}
	token = cmp.Or(token, strings.TrimSpace(f.Env[s.TokenEnv(cfg)]))
	identity, ok := Whoami(ctx, op, strings.TrimSpace(cfg.GetString(onepasswordconfig.Account)), token, f.Env)
	if !ok {
		return secrets.Verdict{Refusal: unsigned(token != "")}
	}
	return secrets.Verdict{Identity: identity}
}

// Asks returns the service account token, the account op uses without a token, the token variable and the op program.
func (s *Store) Asks() []secrets.Ask {
	return []secrets.Ask{{Key: secrets.TokenField, Title: "Service account token"}, {Key: onepasswordconfig.Account},
		{Key: onepasswordconfig.TokenEnv}, {Key: onepasswordconfig.Binary}}
}

// program returns the op program a setup with values uses, empty when there is none, and the one set as written.
func program(f secrets.Fetch, values map[string]string) (op, shown string) {
	pinned, shown := Pinned(f.Config)
	if _, given := values[onepasswordconfig.Binary]; given {
		shown = secrets.Chosen(f.Config, values, onepasswordconfig.Binary)
		pinned = secrets.Expand(f.Config, shown)
	}
	return Find(pinned, SearchPath(f.Env)), shown
}

// Offer lists the accounts op knows on the computer icebath runs on.
func (s *Store) Offer(ctx context.Context, f secrets.Fetch, values map[string]string) (map[string]secrets.Offer, error) {
	op, shown := program(f, values)
	if op == "" {
		return map[string]secrets.Offer{onepasswordconfig.Account: {Refusal: uninstalled(shown)}}, nil
	}
	return map[string]secrets.Offer{onepasswordconfig.Account: known(ctx, f.Config, op, f.Env,
		secrets.Chosen(f.Config, values, onepasswordconfig.Account))}, nil
}

// known offers the accounts op knows. The account in use keeps the value written in inUse, even when that is a ${NAME} reference.
func known(ctx context.Context, cfg *config.Config, op string, env map[string]string, inUse string) secrets.Offer {
	accounts, err := Accounts(ctx, op, env)
	if err != nil {
		return secrets.Offer{Refusal: &secrets.Refusal{Text: err.Error(), Kind: secrets.Classify(err.Error(), rules)}}
	}
	return listed(accounts, inUse, secrets.Expand(cfg, inUse))
}

// listed offers accounts by their sign-in addresses, giving the one with the address read as written, and says what to do when op knows
// none.
func listed(accounts []Account, written, read string) secrets.Offer {
	var offer secrets.Offer
	if len(accounts) == 0 {
		offer.Note = noAccounts
	}
	for _, account := range accounts {
		choice := secrets.Choice{Value: account.Address, Title: account.Address, About: account.Email}
		if read != "" && account.Address == read {
			choice.Value, choice.Current = written, true
		}
		offer.Choices = append(offer.Choices, choice)
	}
	return offer
}

// Settle signs op in with the entered or saved token, or else with the account, and says to save them when op signed in.
func (s *Store) Settle(ctx context.Context, f secrets.Fetch, values map[string]string) (secrets.Settled, error) {
	cfg := f.Config
	op, shown := program(f, values)
	if op == "" {
		return secrets.Settled{Refusal: uninstalled(shown)}, nil
	}
	tokenEnv := cmp.Or(secrets.Chosen(cfg, values, onepasswordconfig.TokenEnv), onepasswordconfig.DefaultTokenEnv)
	given := strings.TrimSpace(values[secrets.TokenField])
	token := cmp.Or(given, strings.TrimSpace(f.Env[strings.TrimSpace(secrets.Expand(cfg, tokenEnv))]))
	// A service account token is enough to sign in, so a setup with a token clears the account.
	account := ""
	if token == "" {
		account = secrets.Chosen(cfg, values, onepasswordconfig.Account)
	}
	identity, ok := Whoami(ctx, op, secrets.Expand(cfg, account), token, f.Env)
	if !ok {
		return secrets.Settled{Refusal: unsigned(token != "")}, nil
	}
	return secrets.Settled{Token: given, TokenEnv: tokenEnv, EnvToken: given == "" && token != "", Identity: identity,
		Settings: chosen(account, values)}, nil
}

// chosen returns the settings to save for an account and for the token variable and the program in values, each as written. An empty one
// clears its setting.
func chosen(account string, values map[string]string) []secrets.Saved {
	saved := func(key, value string) secrets.Saved {
		if value = strings.TrimSpace(value); value == "" {
			return secrets.Saved{Key: key}
		}
		return secrets.Saved{Key: key, Value: value}
	}
	settings := []secrets.Saved{saved(onepasswordconfig.Account, account)}
	for _, key := range []string{onepasswordconfig.TokenEnv, onepasswordconfig.Binary} {
		if value, given := values[key]; given {
			settings = append(settings, saved(key, value))
		}
	}
	return settings
}

// Pickers lists the 1Password accounts the op program on the server's computer knows.
func (s *Store) Pickers() []config.Picker {
	return []config.Picker{{Kind: onepasswordconfig.Accounts, Custom: true, Search: true, Local: true, Choices: s.pickAccounts}}
}

// pickAccounts lists each account by its sign-in address. When the profile runs elsewhere, op is missing or the listing fails, the note
// gives the reason, and people can type an account.
func (s *Store) pickAccounts(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	if away := cfg.Away(); away != nil {
		return config.PickerResult{Note: away.Error()}, nil
	}
	env := s.Host().Existing(cfg)
	pinned, shown := Pinned(cfg)
	op := Find(pinned, SearchPath(env))
	if op == "" {
		return config.PickerResult{Note: uninstalled(shown).Said()}, nil
	}
	offer := known(ctx, cfg, op, env, "")
	result := config.PickerResult{Note: cmp.Or(offer.Refusal.Said(), offer.Note)}
	for _, choice := range offer.Choices {
		result.Options = append(result.Options, config.PickerOption{Value: choice.Value, Title: choice.Title, About: choice.About,
			Group: "1Password accounts"})
	}
	return result, nil
}
