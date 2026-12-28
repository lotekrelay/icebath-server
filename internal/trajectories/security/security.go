package security

import (
	"context"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	"github.com/lotekrelay/icebath-server/v2/internal/security"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions"
	"github.com/lotekrelay/icebath-server/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath-server/v2/internal/trajectories"
)

type checks struct {
	places *sessions.Registry
}

// Register adds the checks of trajectory file permissions and of uploads anyone can read. places holds the upload destinations.
func Register(host *security.Security, places *sessions.Registry) {
	host.Register(checks{places: places})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "trajectories.readable", Title: "Trajectory file permissions", Run: readable},
		{Name: "trajectories.upload", Title: "Public session uploads", Online: true, Run: c.public},
	}
}

// readable checks whether other users can read or modify the trajectories folder or its contents.
func readable(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	root := trajectories.Folder(cfg)
	var open []string
	var reach security.Reach
	filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if found, err := security.Others(path); err == nil && found.Open() {
			if len(open) == 0 {
				reach = found
			}
			open = append(open, path)
		}
		return nil
	})
	if len(open) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Others can " + reach.Said() + " profile trajectories",
		About:   reach.Subject() + " can " + reach.Said() + " " + open[0] + ", which stores prompts, agent replies, and tool results.",
		Fix:     "Restrict the trajectories folder to your user, or set a private Folder under Trajectories in /settings.",
		Repairs: "Makes the trajectories folder and its contents readable only by you.",
		Repair: func(context.Context) (string, error) {
			for _, path := range open {
				if err := security.Private(path); err != nil {
					return "", err
				}
			}
			return "Restricted trajectories to owner-only access.", nil
		}}}, nil
}

// public flags the places anyone can read that received profile trajectories or traces.
func (c checks) public(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	seen := map[string]bool{}
	var out []security.Finding
	for _, upload := range export.Uploads(export.Exports(cfg.ProfileDir(cfg.Profile()))) {
		key := upload.Destination + ":" + upload.Address + ":" + upload.Place
		if !upload.Public || seen[key] {
			continue
		}
		seen[key] = true
		title := upload.Destination
		finding := security.Finding{Key: key, Severity: security.Medium,
			About: "Uploaded trajectories or traces contain agent prompts and actions. Known secrets are masked, but other session " +
				"content (such as read files) is public."}
		if place, err := c.places.Uploading(upload.Destination); err == nil {
			title = place.Destination().Title
			if _, ok := place.(sessions.Hiding); ok {
				finding.Repairs = "Makes " + upload.Place + " private with the credential the profile keeps for " + title + "."
				finding.Repair = func(ctx context.Context) (string, error) {
					ctx, cancel := context.WithTimeout(ctx, time.Minute)
					defer cancel()
					if err := export.Hidden(ctx, cfg, c.places, upload); err != nil {
						return "", err
					}
					return upload.Place + " on " + title + " is now private.", nil
				}
			}
		}
		finding.Title = "Profile sessions were uploaded to " + upload.Place + " on " + title + ", which anyone can read"
		finding.Fix = "Make it private in your " + title + " settings, or delete data you did not intend to share."
		out = append(out, finding)
	}
	return out, nil
}
