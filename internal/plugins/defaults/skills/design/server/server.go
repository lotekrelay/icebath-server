package server

import (
	"context"
	"strconv"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath-server/v2/internal/config"
	designconfig "github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath-server/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath-server/v2/internal/server"
	designv1 "github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/design/v1"
	"github.com/lotekrelay/icebath-server/v2/pkg/gen/icebath/plugins/design/v1/designv1connect"
)

type service struct {
	config *config.Config
	packs  *packs.Packs
	verbs  *Verbs
}

// Register mounts the design skills Connect service and returns Verbs for slash commands.
func Register(registry *server.Registry, cfg *config.Config, p *packs.Packs) *Verbs {
	verbs := &Verbs{config: cfg, packs: p}
	registry.Register(&service{config: cfg, packs: p, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	designv1connect.RegisterDesignServiceHandler(services, s)
}

func (s *service) Status(ctx context.Context, request *designv1.StatusRequest) (*designv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	served := map[string][]string{}
	for _, p := range s.packs.Skills().Scope(cfg, "").Plugins() {
		served[p.Namespace] = append(served[p.Namespace], p.Qualified())
	}
	response := &designv1.StatusResponse{Checks: packs.On(cfg, packs.Impeccable) && !packs.HooksOff(cfg), Overrides: packs.Overrides(cfg),
		LintEverywhere: cfg.GetBool(designconfig.HallmarkLint), LintProjects: cfg.GetStringSlice(designconfig.HallmarkLintProjects)}
	manifests := s.packs.Manifests(cfg)
	for _, pack := range packs.List() {
		manifest := manifests[pack.Name]
		response.Packs = append(response.Packs, &designv1.Pack{Name: pack.Name, Title: pack.Title, About: pack.About,
			Version: manifest.Version, License: manifest.License, Homepage: manifest.Homepage, Author: manifest.Author.Name,
			On: cfg.GetBool(pack.Key), Skills: served[pack.Name], Setting: pack.Key})
	}
	if tree, err := s.packs.Tree(cfg); err == nil {
		response.Folder = tree.Root
	}
	if node, ok := s.packs.Node(); ok {
		response.Node = node
	}
	if report, err := s.verbs.Engine(ctx, cfg, false); err == nil {
		response.Engine = engineMessage(report)
	}
	titles, words := packs.CheckTitles(), packs.OutcomeWords()
	for _, t := range s.packs.Tallies() {
		response.Tallies = append(response.Tallies, &designv1.Tally{Check: t.Check, Outcome: t.Outcome, Count: int32(t.Count),
			Said: titles[t.Check] + ": " + strconv.Itoa(t.Count) + " " + words[t.Outcome]})
	}
	return response, nil
}

func engineMessage(report EngineReport) *designv1.Engine {
	out := &designv1.Engine{Program: report.Engine.Program, Version: report.Engine.Version, Source: report.Engine.Source,
		Pinned: report.Pinned, Asset: report.Asset, Cache: report.Cache, Passed: report.Passed}
	if report.Err != nil {
		out.Error = report.Err.Error()
	}
	return out
}
