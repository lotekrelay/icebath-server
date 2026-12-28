package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/config"
	onepasswordsecrets "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/onepassword/secrets"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsserver "github.com/lotekrelay/icebath-server/v2/internal/secrets/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/slash/views"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// usage is how /onepassword is called.
const usage = "[@profile] [status | accounts | setup [<account>] | token]"

// guide is what /onepassword help answers.
const guide = "**/onepassword**: 1Password, which fills variables from op:// references through op, the 1Password CLI.\n" +
	"\n" +
	"  `/onepassword`, `status`                     The settings, op, the account op is signed in to and the mapped variables\n" +
	"  `accounts`                                   The 1Password accounts op knows on the computer icebath runs on\n" +
	"  `setup [account]`                            Sign op in with the saved service account token, or else with the account op " +
	"knows, and turn 1Password on\n" +
	"\n" +
	"Start with @profile to act on another profile. Map variables, turn 1Password on and off, and see what it loaded with /secrets, such " +
	"as /secrets set onepassword OPENAI_API_KEY op://Private/OpenAI/credential. A service account token is never typed in chat: save " +
	"one from your icebath client. " + onepasswordconfig.TokenHelp

// tokenless is what /onepassword token answers, since a token is never typed in chat.
const tokenless = "A service account token is never typed in chat. Save or replace it from your icebath client. " +
	onepasswordconfig.TokenHelp

type commands struct {
	verbs *secretsserver.Verbs
}

// Register adds /onepassword to registry. verbs are what SecretService does.
func Register(registry *slash.Registry, verbs *secretsserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{
		Name:        onepasswordconfig.Name,
		Usage:       usage,
		Help:        "Set up 1Password and see the account op signs in to",
		Run:         c.run,
		LocalOnly:   true,
		Sessionless: true,
		ReadOnly:    true,
		// Setting 1Password up changes the secrets loaded into the profile, which SecretService holds to CanLower.
		Who: []slash.Who{{Verbs: []string{"setup"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "changes the secrets loaded into this profile"}},
	}})
}

// run answers /onepassword for the profile an "@profile" prefix names, or the caller's: bare and with status with the 1Password state,
// and after a verb with what the verb did.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	words, err := strs.Chat(rest)
	if err != nil {
		return slash.Answered("", slash.Wrong(onepasswordconfig.Name, usage, strs.Sentence(err.Error())))
	}
	verb := "status"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	if slash.Helping(verb) || slash.Asked(words, 0) {
		return guide, nil
	}
	given, err := slash.Parse(onepasswordconfig.Name, verb, usage, slash.Options{}, rest, words)
	if err != nil {
		return slash.Answered("", err)
	}
	if away := cfg.Away(); away != nil {
		return "", errors.New(away.Error())
	}
	return slash.Answered(c.verb(ctx, cfg, verb, given))
}

// verb does what verb says with the words given after it. Who may set 1Password up is the command's rule (Who).
func (c commands) verb(ctx context.Context, cfg *config.Config, verb string, given slash.Given) (string, error) {
	switch verb {
	case "status":
		if len(given.Words) > 0 {
			return "", given.Wrong("/onepassword status takes nothing after it.")
		}
		return c.status(ctx, cfg)
	case "accounts":
		if len(given.Words) > 0 {
			return "", given.Wrong("/onepassword accounts takes nothing after it.")
		}
		return c.accounts(ctx, cfg)
	case "setup":
		if len(given.Words) > 1 {
			return "", given.Wrong("Give one account at most, such as /onepassword setup my.1password.com.")
		}
		account := ""
		if len(given.Words) == 1 {
			account = given.Words[0]
		}
		return c.setup(ctx, cfg, account)
	case "token":
		return "", errors.New(tokenless)
	}
	return "", given.Wrong("/onepassword has no " + strs.Typed(verb) + ". Send /onepassword help for what it does.")
}

// status says the 1Password settings of cfg's profile, op, the account op is signed in to and the mapped variables.
func (c commands) status(ctx context.Context, cfg *config.Config) (string, error) {
	source, err := c.verbs.Source(ctx, cfg, onepasswordconfig.Name)
	if err != nil {
		return "", err
	}
	set := "not set"
	if source.GetTokenSet() {
		set = "set"
	}
	lines := []string{"**1Password**: " + strs.OnOff(source.GetEnabled()), "- Token: " + source.GetTokenEnv() + ", " + set}
	for _, fact := range source.GetFacts() {
		lines = append(lines, "- "+fact.GetLabel()+": "+fact.GetValue())
	}
	lines = append(lines, "- Keys file: "+source.GetEnvPath())
	for _, binding := range source.GetBindings() {
		lines = append(lines, "- "+binding.GetVariable()+" from "+binding.GetReference())
	}
	switch needs := source.GetNeeds(); {
	case needs == onepasswordsecrets.NeedsProgram:
	case needs == onepasswordsecrets.NeedsSignIn:
		lines = append(lines, "op is not signed in and no service account token is set, so 1Password loads nothing. Sign op in, or save a "+
			"token from your icebath client.")
	case needs == onepasswordsecrets.NeedsVariables:
		lines = append(lines, "No variable is mapped yet. Map one with /secrets set "+onepasswordconfig.Name+" <VARIABLE> <op reference>.")
	case source.GetError() != "":
		lines = append(lines, strings.TrimSpace("The last load failed. "+strs.Full(source.GetError())+" "+source.GetRemedy()))
	case !source.GetEnabled():
		lines = append(lines, "Turn it on with /secrets on "+onepasswordconfig.Name+", or set it up with /onepassword setup.")
	}
	return strings.Join(lines, "\n"), nil
}

// accounts says the 1Password accounts op knows on the computer icebath runs on.
func (c commands) accounts(ctx context.Context, cfg *config.Config) (string, error) {
	form, err := c.verbs.SetupForm(ctx, cfg, onepasswordconfig.Name, nil)
	if err != nil {
		return "", err
	}
	for _, field := range form.GetFields() {
		if field.GetKey() != onepasswordconfig.Account {
			continue
		}
		switch refusal := field.GetRefusal(); {
		case refusal.GetKind() == string(secrets.BinaryMissing):
			return refusal.GetRemedy(), nil
		case refusal != nil:
			return "", errors.New(said(refusal))
		case len(field.GetChoices()) == 0:
			return field.GetNote(), nil
		}
		lines := []string{"Accounts op knows:"}
		for _, account := range field.GetChoices() {
			lines = append(lines, "- "+account.GetTitle()+" ("+account.GetAbout()+")")
		}
		return strings.Join(append(lines, "Set 1Password up with one with /onepassword setup <account>."), "\n"), nil
	}
	return "", errors.New("1Password did not offer any accounts.")
}

// said says why 1Password refused and what to do about it.
func said(refusal *secretsv1.Refusal) string {
	return strings.TrimSpace(refusal.GetText() + " " + refusal.GetRemedy())
}

// setup signs op in with the saved token, or else with account or op's default account, and turns 1Password on once op signed in.
func (c commands) setup(ctx context.Context, cfg *config.Config, account string) (string, error) {
	set, err := c.verbs.Setup(ctx, cfg, onepasswordconfig.Name, map[string]string{onepasswordconfig.Account: account})
	if err != nil {
		return "", err
	}
	if refusal := set.GetRefusal(); refusal != nil {
		return "", errors.New(said(refusal))
	}
	signed := "1Password is on, signed in as " + set.GetIdentity() + "."
	if set.GetEnvToken() {
		signed = "1Password is on, signed in as " + set.GetIdentity() + " with the token in " + set.GetTokenEnv() + "."
	}
	return signed + " Map variables with /secrets set " + onepasswordconfig.Name + " <VARIABLE> <op reference>.", nil
}
