package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardensecrets "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	secretsserver "github.com/lotekrelay/icebath-server/v2/internal/secrets/server"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	"github.com/lotekrelay/icebath-server/v2/internal/slash"
	"github.com/lotekrelay/icebath-server/v2/internal/slash/views"
	secretsv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// usage is how /bitwarden is called.
const usage = "[@profile] [status | projects | setup <project> [us | eu | <server URL>] | token]"

// guide is what /bitwarden help answers.
const guide = "**/bitwarden**: Bitwarden Secrets Manager, which loads every secret of one project into the profile through bws.\n" +
	"\n" +
	"  `/bitwarden`, `status`                       The settings, the bws program and whether the saved access token works\n" +
	"  `projects`                                   The projects the saved access token sees on the saved server\n" +
	"  `setup <project> [us|eu|server URL]`         Load a project, by its name or its ID, with the saved access token, and turn " +
	"Bitwarden on for it and the server\n" +
	"\n" +
	"Start with @profile to act on another profile. Turn Bitwarden on and off, see what it loaded, and load it again with /secrets. An " +
	"access token is never typed in chat: save one from your icebath client. " + bitwardenconfig.TokenHelp

// tokenless is what /bitwarden token answers, since an access token is never typed in chat.
const tokenless = "An access token is never typed in chat. Save or replace it from your icebath client. " + bitwardenconfig.TokenHelp

type commands struct {
	verbs *secretsserver.Verbs
}

// Register adds /bitwarden to registry. verbs are what SecretService does.
func Register(registry *slash.Registry, verbs *secretsserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{
		Name:        bitwardenconfig.Name,
		Usage:       usage,
		Help:        "Set up Bitwarden Secrets Manager and check its token",
		Run:         c.run,
		LocalOnly:   true,
		Sessionless: true,
		ReadOnly:    true,
		// Setting Bitwarden up changes the secrets loaded into the profile, which SecretService holds to CanLower.
		Who: []slash.Who{{Verbs: []string{"setup"}, Callers: slash.Clients, Grant: server.CanLower,
			Because: "changes the secrets loaded into this profile"}},
	}})
}

// run answers /bitwarden for the profile an "@profile" prefix names, or the caller's: bare and with status with the Bitwarden state,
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
		return slash.Answered("", slash.Wrong(bitwardenconfig.Name, usage, strs.Sentence(err.Error())))
	}
	verb := "status"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	if slash.Helping(verb) || slash.Asked(words, 0) {
		return guide, nil
	}
	given, err := slash.Parse(bitwardenconfig.Name, verb, usage, slash.Options{}, rest, words)
	if err != nil {
		return slash.Answered("", err)
	}
	if away := cfg.Away(); away != nil {
		return "", errors.New(away.Error())
	}
	return slash.Answered(c.verb(ctx, cfg, verb, given))
}

// verb does what verb says with the words given after it. Who may set Bitwarden up is the command's rule (Who).
func (c commands) verb(ctx context.Context, cfg *config.Config, verb string, given slash.Given) (string, error) {
	switch verb {
	case "status":
		if len(given.Words) > 0 {
			return "", given.Wrong("/bitwarden status takes nothing after it.")
		}
		return c.status(ctx, cfg)
	case "projects":
		if len(given.Words) > 0 {
			return "", given.Wrong("/bitwarden projects takes nothing after it.")
		}
		return c.projects(ctx, cfg)
	case "setup":
		if len(given.Words) == 0 || len(given.Words) > 2 {
			return "", given.Wrong("Give the project, by its name or its ID, and then us, eu or the URL of your server when it is not the " +
				"saved one.")
		}
		return c.setup(ctx, cfg, given.Words)
	case "token":
		return "", errors.New(tokenless)
	}
	return "", given.Wrong("/bitwarden has no " + strs.Typed(verb) + ". Send /bitwarden help for what it does.")
}

// status says the Bitwarden settings of cfg's profile, the bws program and whether the saved access token works.
func (c commands) status(ctx context.Context, cfg *config.Config) (string, error) {
	source, err := c.verbs.Source(ctx, cfg, bitwardenconfig.Name)
	if err != nil {
		return "", err
	}
	checked, err := c.verbs.Check(ctx, cfg, bitwardenconfig.Name)
	if err != nil {
		return "", err
	}
	set := "not set"
	if source.GetTokenSet() {
		set = "set"
	}
	lines := []string{"**Bitwarden Secrets Manager**: " + strs.OnOff(source.GetEnabled()), "- Token: " + source.GetTokenEnv() + ", " + set}
	switch {
	case checked.GetSkipped() != "":
		lines = append(lines, "- Token check: not run. "+checked.GetSkipped())
	case checked.GetPassed():
		lines = append(lines, strings.TrimSpace("- Token check: Bitwarden accepts it. "+checked.GetNote()))
	default:
		lines = append(lines, "- Token check: refused. "+said(checked.GetRefusal()))
	}
	for _, warning := range checked.GetWarnings() {
		lines = append(lines, "- Warning: "+warning)
	}
	for _, fact := range source.GetFacts() {
		lines = append(lines, "- "+fact.GetLabel()+": "+fact.GetValue())
	}
	lines = append(lines, "- Keys file: "+source.GetEnvPath())
	switch {
	case !source.GetTokenSet():
		lines = append(lines, "Save an access token from your icebath client, then set Bitwarden up with /bitwarden setup <project>.")
	case strings.TrimSpace(cfg.GetString(bitwardenconfig.ProjectID)) == "":
		lines = append(lines, "Choose a project with /bitwarden projects, then set Bitwarden up with /bitwarden setup <project>.")
	case checked.GetPassed() && checked.GetRemedy() != "":
		lines = append(lines, checked.GetRemedy())
	case !source.GetEnabled():
		lines = append(lines, "Turn it on with /secrets on "+bitwardenconfig.Name+".")
	}
	return strings.Join(lines, "\n"), nil
}

// said says why Bitwarden refused and what to do about it.
func said(refusal *secretsv1.Refusal) string {
	return strings.TrimSpace(refusal.GetText() + " " + refusal.GetRemedy())
}

// projects says the projects the saved access token sees on the saved server of cfg's profile.
func (c commands) projects(ctx context.Context, cfg *config.Config) (string, error) {
	form, err := c.verbs.SetupForm(ctx, cfg, bitwardenconfig.Name, nil)
	if err != nil {
		return "", err
	}
	if !field(form, secrets.TokenField).GetSet() {
		return "", errors.New("No access token is saved. Save one from your icebath client. " + bitwardenconfig.TokenHelp)
	}
	for _, key := range []string{bitwardenconfig.ServerURL, bitwardenconfig.ProjectID} {
		if refusal := field(form, key).GetRefusal(); refusal != nil {
			return "", errors.New(said(refusal))
		}
	}
	offered := field(form, bitwardenconfig.ProjectID)
	if len(offered.GetChoices()) == 0 {
		return offered.GetNote(), nil
	}
	lines := []string{"Projects the access token sees:"}
	for _, project := range offered.GetChoices() {
		lines = append(lines, "- "+project.GetTitle()+" ("+project.GetValue()+")")
	}
	return strings.Join(append(lines, "Set Bitwarden up for one with /bitwarden setup <project>."), "\n"), nil
}

// field returns the field with key in form, or nil when form does not have that field.
func field(form *secretsv1.SetupFormResponse, key string) *secretsv1.Field {
	for _, field := range form.GetFields() {
		if field.GetKey() == key {
			return field
		}
	}
	return nil
}

// setup sets Bitwarden up with the saved access token for the project words name, by its name or its ID, on the server the second
// word names (us, eu or a URL) or the saved server, and says what the next load does with each secret.
func (c commands) setup(ctx context.Context, cfg *config.Config, words []string) (string, error) {
	values := map[string]string{}
	if len(words) == 2 {
		target := words[1]
		for _, region := range bitwardensecrets.Regions() {
			if strings.EqualFold(words[1], region.ID) && region.ID != bitwardensecrets.Own {
				target = region.Server(strings.TrimSpace(cfg.Plain().Getenv(bitwardenconfig.ServerURLEnv)))
			}
		}
		values[bitwardenconfig.ServerURL] = target
	}
	project := words[0]
	// When the form does not list any projects, the word stays as the ID, and setup says what is wrong.
	if form, err := c.verbs.SetupForm(ctx, cfg, bitwardenconfig.Name, values); err == nil {
		for _, each := range field(form, bitwardenconfig.ProjectID).GetChoices() {
			if strings.EqualFold(each.GetTitle(), project) {
				project = each.GetValue()
				break
			}
		}
	}
	values[bitwardenconfig.ProjectID] = project
	set, err := c.verbs.Setup(ctx, cfg, bitwardenconfig.Name, values)
	if err != nil {
		return "", err
	}
	if refusal := set.GetRefusal(); refusal != nil {
		return "", errors.New(said(refusal))
	}
	lines := []string{"Bitwarden is on and loads project " + words[0] + ". What it does with each secret on every start:"}
	if len(set.GetPreview().GetOutcomes()) == 0 {
		lines = []string{"Bitwarden is on and loads project " + words[0] + ", which holds no secret yet."}
	}
	for _, outcome := range set.GetPreview().GetOutcomes() {
		lines = append(lines, "- "+outcome.GetName()+": "+outcome.GetSaid())
	}
	for _, warning := range set.GetPreview().GetWarnings() {
		lines = append(lines, "Warning: "+strs.Full(warning))
	}
	return strings.Join(lines, "\n"), nil
}
