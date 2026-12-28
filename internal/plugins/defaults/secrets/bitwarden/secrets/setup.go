package secrets

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	bitwardenconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/lotekrelay/icebath-server/v2/internal/secrets"
	"github.com/lotekrelay/icebath-server/v2/pkg/strs"
)

// needsToken is the refusal for a setup without an entered or saved access token.
const needsToken = "Bitwarden requires an access token. Create the token in the Bitwarden web app under Secrets Manager › Machine accounts › " +
	"Access tokens, and save it from your icebath client."

// oddToken warns about a token that does not look like a Secrets Manager access token.
const oddToken = "The token does not start with 0., so it may not be a Bitwarden Secrets Manager access token."

// Remedies for the causes in a Refusal, for a token that cannot see any project, for a missing token and for a missing bws.
const (
	regionRemedy = "This usually means the token is for another Bitwarden region. Set up Bitwarden again and choose that region."
	tokenRemedy  = "The access token is wrong or was revoked. Check it in the Bitwarden web app."
	noProject    = "This token cannot see any project. Give its machine account a project in the Bitwarden web app."
	noToken      = "Enter an access token to list the projects it sees."
	installHint  = "Install bws with /programs install bws, or download it from " + ManualDownload + "."
)

// failure returns the refusal for a failed project listing, with its kind and the remedy for its cause.
func failure(refusal *Refusal) *secrets.Refusal {
	switch refusal.Cause {
	case "region":
		return &secrets.Refusal{Text: refusal.Text, Kind: secrets.AuthFailed, Remedy: regionRemedy}
	case "token":
		return &secrets.Refusal{Text: refusal.Text, Kind: secrets.AuthFailed, Remedy: tokenRemedy}
	}
	return &secrets.Refusal{Text: refusal.Text, Kind: secrets.Classify(refusal.Text, rules)}
}

// uninstalled is the refusal for a check that needs bws when the install failed with err.
func uninstalled(err error) *secrets.Refusal {
	return &secrets.Refusal{Text: "Failed to install bws. " + strs.Full(err.Error()), Kind: secrets.BinaryMissing,
		Remedy: installHint}
}

// provide locates bws or installs it when it is missing.
func (s *Store) provide(ctx context.Context, cfg *config.Config) (string, *secrets.Refusal) {
	if binary := s.Find(ctx, cfg, false); binary != "" {
		return binary, nil
	}
	binary, err := s.Install(ctx, cfg)
	if err != nil {
		return "", uninstalled(err)
	}
	return binary, nil
}

// doubts returns the warnings about how token looks.
func doubts(token string) []string {
	if strings.HasPrefix(token, "0.") {
		return nil
	}
	return []string{oddToken}
}

// address trims a server URL the way it is saved and refuses one bws cannot reach.
func address(text string) (string, error) {
	trimmed := Address(text)
	if err := CheckAddress(trimmed); err != nil {
		return "", &secrets.Unusable{Text: err.Error()}
	}
	return trimmed, nil
}

// Verify lists the projects token sees on the saved server, or the saved token's when it is empty, and says how many there are and
// whether the project in settings is one of them.
func (s *Store) Verify(ctx context.Context, f secrets.Fetch, token string) secrets.Verdict {
	cfg := f.Config
	var binary string
	if token == "" {
		if token = strings.TrimSpace(f.Env[s.TokenEnv(cfg)]); token == "" {
			return secrets.Verdict{Skipped: "No access token is set.", Remedy: "Save an access token from your icebath client."}
		}
		if binary = s.Find(ctx, cfg, false); binary == "" {
			return secrets.Verdict{Skipped: "The bws program is not installed.", Remedy: installHint}
		}
	} else {
		var refusal *secrets.Refusal
		if binary, refusal = s.provide(ctx, cfg); refusal != nil {
			return secrets.Verdict{Refusal: refusal}
		}
	}
	verdict := secrets.Verdict{Warnings: doubts(token)}
	projects, refusal := s.Projects(ctx, binary, token, strings.TrimSpace(cfg.GetString(bitwardenconfig.ServerURL)), f.Env)
	if refusal != nil {
		verdict.Refusal = failure(refusal)
		return verdict
	}
	verdict.Note = "The token sees " + strs.Count(len(projects), "project") + "."
	verdict.Remedy = reach(cfg, projects)
	return verdict
}

// reach says what to do when the token cannot see any project, or sees other projects but not the project in settings.
func reach(cfg *config.Config, projects []Project) string {
	if len(projects) == 0 {
		return noProject
	}
	if project := hidden(cfg, projects); project != "" {
		return "The token cannot see project " + project + ". Give its machine account that project in the Bitwarden web app, or set up " +
			"Bitwarden again to choose a project it sees."
	}
	return ""
}

// hidden returns the configured project ID as written if the token sees other projects but not the configured one.
func hidden(cfg *config.Config, projects []Project) string {
	project := secrets.Chosen(cfg, nil, bitwardenconfig.ProjectID)
	read := secrets.Expand(cfg, project)
	if project == "" || len(projects) == 0 || slices.ContainsFunc(projects, func(p Project) bool { return p.ID == read }) {
		return ""
	}
	return project
}

// Asks returns the access token, the server and the project Bitwarden is set up with.
func (s *Store) Asks() []secrets.Ask {
	return []secrets.Ask{{Key: secrets.TokenField, Title: "Access token", Need: true}, {Key: bitwardenconfig.ServerURL},
		{Key: bitwardenconfig.ProjectID, Need: true}}
}

// Offer lists the Bitwarden regions as servers, and the projects the entered or saved token sees on the server.
func (s *Store) Offer(ctx context.Context, f secrets.Fetch, values map[string]string) (map[string]secrets.Offer, error) {
	cfg := f.Config
	server := secrets.Chosen(cfg, values, bitwardenconfig.ServerURL)
	target, err := address(server)
	if err != nil {
		if _, given := values[bitwardenconfig.ServerURL]; given {
			return nil, err
		}
		return map[string]secrets.Offer{bitwardenconfig.ServerURL: {Choices: servers(cfg, server, ""),
			Refusal: &secrets.Refusal{Text: err.Error(), Kind: secrets.NotConfigured, Remedy: "Choose the server again."}}}, nil
	}
	fallback := ""
	if target == "" {
		fallback = strings.TrimSpace(f.Env[bitwardenconfig.ServerURLEnv])
	}
	reached := secrets.Offer{Choices: servers(cfg, target, fallback)}
	if fallback != "" {
		reached.Note = "bws uses " + fallback + " from " + bitwardenconfig.ServerURLEnv + " while no server is set here."
	}
	return map[string]secrets.Offer{bitwardenconfig.ServerURL: reached, bitwardenconfig.ProjectID: s.projects(ctx, f, values, target)}, nil
}

// servers returns the regions as choices, with the region of target, or of fallback when target is empty, as the one in use. fallback
// is the BWS_SERVER_URL bws reads when no server is set, so the US cloud is then chosen by its URL.
func servers(cfg *config.Config, target, fallback string) []secrets.Choice {
	in := RegionOf(cmp.Or(secrets.Expand(cfg, target), fallback))
	var out []secrets.Choice
	for _, region := range Regions() {
		out = append(out, secrets.Choice{Value: region.Server(fallback), Title: region.Title, About: region.Detail, Current: region.ID == in,
			Typed: region.ID == Own})
	}
	return out
}

// projects lists the projects the token in values, or else the saved one, sees on target. It installs bws first when it is missing.
func (s *Store) projects(ctx context.Context, f secrets.Fetch, values map[string]string, target string) secrets.Offer {
	cfg := f.Config
	token := cmp.Or(strings.TrimSpace(values[secrets.TokenField]), strings.TrimSpace(f.Env[s.TokenEnv(cfg)]))
	if token == "" {
		return secrets.Offer{Note: noToken}
	}
	binary, missing := s.provide(ctx, cfg)
	if missing != nil {
		return secrets.Offer{Refusal: missing}
	}
	projects, refusal := s.Projects(ctx, binary, token, secrets.Expand(cfg, target), f.Env)
	if refusal != nil {
		return secrets.Offer{Refusal: failure(refusal)}
	}
	return listed(cfg, projects, secrets.Chosen(cfg, values, bitwardenconfig.ProjectID))
}

// listed offers projects and says what to do when there are none. The project in use keeps the value written in inUse, even when that is a
// ${NAME} reference.
func listed(cfg *config.Config, projects []Project, inUse string) secrets.Offer {
	var offer secrets.Offer
	if len(projects) == 0 {
		offer.Note = noProject
	}
	read := secrets.Expand(cfg, inUse)
	for _, project := range projects {
		choice := secrets.Choice{Value: project.ID, Title: project.Name, About: project.ID}
		if read != "" && project.ID == read {
			choice.Value, choice.Current = inUse, true
		}
		offer.Choices = append(offer.Choices, choice)
	}
	return offer
}

// Settle loads the project with the entered or saved token from the server, and says to save them when the load works.
func (s *Store) Settle(ctx context.Context, f secrets.Fetch, values map[string]string) (secrets.Settled, error) {
	cfg := f.Config
	given := strings.TrimSpace(values[secrets.TokenField])
	token := cmp.Or(given, strings.TrimSpace(f.Env[s.TokenEnv(cfg)]))
	project := secrets.Chosen(cfg, values, bitwardenconfig.ProjectID)
	switch {
	case token == "":
		return secrets.Settled{}, &secrets.Unusable{Text: needsToken}
	case project == "":
		return secrets.Settled{}, &secrets.Unusable{Text: "Select the Bitwarden project to load secrets from."}
	}
	target, err := address(secrets.Chosen(cfg, values, bitwardenconfig.ServerURL))
	if err != nil {
		return secrets.Settled{}, err
	}
	binary, missing := s.provide(ctx, cfg)
	if missing != nil {
		return secrets.Settled{Refusal: missing}, nil
	}
	// Expand ${NAME} references for bws while the settings keep them as written.
	pulled, warnings, err := s.Pull(ctx, cfg, Pull{Token: token, Project: secrets.Expand(cfg, project), Server: secrets.Expand(cfg, target),
		Binary: binary, Dir: cfg.ProfileDir(cfg.Profile()), Env: f.Env})
	if err != nil {
		return secrets.Settled{Refusal: &secrets.Refusal{Text: strs.Sentence(err.Error()), Kind: secrets.Classify(err.Error(), rules)}}, nil
	}
	return secrets.Settled{Token: given, EnvToken: given == "", Settings: chosen(project, target), Loaded: pulled,
		Warnings: append(warnings, doubts(token)...)}, nil
}

// chosen returns the settings to save for a project and a server as written. An empty server clears the setting, so bws uses the US cloud.
func chosen(project, server string) []secrets.Saved {
	var kept any
	if server != "" {
		kept = server
	}
	return []secrets.Saved{{Key: bitwardenconfig.ProjectID, Value: project}, {Key: bitwardenconfig.ServerURL, Value: kept}}
}
