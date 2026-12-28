package credentials

import (
	"strings"

	"github.com/lotekrelay/icebath-server/v2/internal/profile"
	"github.com/lotekrelay/icebath-server/v2/internal/provider"
	"github.com/lotekrelay/icebath-server/v2/pkg/httpx"
)

// Lend configures the provider registry used to borrow default-profile accounts for named profiles and to read the traits of API formats.
func (c *Credentials) Lend(providers *provider.Registry) {
	c.pool.providers = providers
}

// lent returns the provider registry Lend configured, or nil before it.
func (r *Registry) lent() *provider.Registry {
	p := r.pool
	if p == nil {
		p = r.root().pool
	}
	if p == nil {
		return nil
	}
	return p.providers
}

// Lender returns the default-profile provider from which instance can borrow accounts, or false if ineligible.
func (r *Registry) Lender(instance provider.Instance) (provider.Instance, bool) {
	providers := r.lent()
	if providers == nil {
		return provider.Instance{}, false
	}
	return lenderOf(providers, instance)
}

// lenderOf returns the default-profile lender for instance if it has no own accounts, does not run as a program, and shares the base origin.
func lenderOf(providers *provider.Registry, instance provider.Instance) (provider.Instance, bool) {
	cfg := instance.Settings.Config()
	if cfg == nil || !instance.Known || len(instance.Accounts) > 0 || runsProgram(providers, instance) {
		return provider.Instance{}, false
	}
	if name := cfg.Profile(); name == "" || name == profile.Default {
		return provider.Instance{}, false
	}
	lender, ok := providers.Instance(cfg.In(profile.Default), instance.ID)
	if !ok || lender.Spec.Name != instance.Spec.Name || len(lender.Accounts) == 0 || runsProgram(providers, lender) {
		return provider.Instance{}, false
	}
	at, there := strings.TrimSpace(instance.Spec.BaseURL), strings.TrimSpace(lender.Spec.BaseURL)
	if at != there && !httpx.SameBaseOrigin(there, at) {
		return provider.Instance{}, false
	}
	return lender, true
}

// runsProgram reports whether instance is an agent that runs as a program, where sign-ins belong to each profile individually.
func runsProgram(providers *provider.Registry, instance provider.Instance) bool {
	if providers.Traits(instance.Spec.Mode).Agent {
		return true
	}
	kind, ok := providers.Spec(instance.Spec.Name)
	return ok && providers.Traits(kind.Mode).Agent
}
