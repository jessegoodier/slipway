package main

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
)

// Orchestrator is the user's choice. Bedrock is an SSO grant captured at claim time.
// Neither an admin's persona override nor a browser field can confer it.
type workspaceConfig struct {
	Orchestrator string
	Bedrock      bool
}

func (g *gateway) creationConfig(r *http.Request) (workspaceConfig, bool) {
	ui, ok := selectedUI(r)
	return workspaceConfig{Orchestrator: ui, Bedrock: g.bedrockGroups.member(r.Header.Values(g.groupsHeader))}, ok
}

func selectedUI(r *http.Request) (string, bool) {
	ui := r.PostFormValue("orchestrator")
	return ui, len(r.PostForm["orchestrator"]) == 1 && (ui == "quark" || ui == "t3" || ui == "paperclip")
}

func (c workspaceConfig) UIName() string {
	if c.Orchestrator == "t3" {
		return "T3 Code"
	}
	if c.Orchestrator == "paperclip" {
		return "Paperclip"
	}
	return "Quark"
}

// Immutable template variants share the persona image/version. Keep the prefix order
// in sync with charts/slipway/templates/_workspaces.tpl. An empty UI is legacy Quark.
func (c workspaceConfig) prefix() string {
	prefix := ""
	if c.Orchestrator == "t3" || c.Orchestrator == "paperclip" {
		prefix = c.Orchestrator + "-"
	}
	if c.Bedrock {
		prefix += "br-"
	}
	return prefix
}

func sourceTemplate(name string) string {
	name = strings.TrimPrefix(name, "paperclip-")
	return strings.TrimPrefix(strings.TrimPrefix(name, "t3-"), "br-")
}

func (p *ateProvisioner) actorTemplate(persona string, cfg workspaceConfig) (*ateapi.ActorTemplate, error) {
	if !personaName.MatchString(persona) {
		return nil, fmt.Errorf("invalid persona %q", persona)
	}
	t, err := loadProto[ateapi.ActorTemplate](templatePath(p.templateDir, persona))
	if err != nil {
		return nil, err
	}
	if t.Metadata == nil || len(t.Containers) == 0 {
		return nil, fmt.Errorf("incomplete template for %s", persona)
	}
	c := t.Containers[0]
	for _, e := range c.Env {
		if e.Name == "WORKSPACE_UI" || e.Name == "CLAUDE_CODE_USE_BEDROCK" {
			return nil, fmt.Errorf("reserved setting %s in persona %s", e.Name, persona)
		}
	}
	switch cfg.Orchestrator {
	case "quark", "":
	case "t3", "paperclip":
		c.Env = append(c.Env, &ateapi.EnvVar{Name: "WORKSPACE_UI", Value: cfg.Orchestrator})
	default:
		return nil, fmt.Errorf("unknown orchestrator %q", cfg.Orchestrator)
	}
	// Substrate uses short HTTP checks. Paperclip has a dedicated readiness
	// endpoint that avoids serving the board and its runtime branding.
	if cfg.Orchestrator == "paperclip" {
		if c.GetWakeupProbe().GetHttpGet() == nil {
			return nil, fmt.Errorf("missing HTTP wakeup probe for %s", persona)
		}
		c.WakeupProbe.HttpGet.Path = "/quark8s/ready"
	}
	if cfg.Bedrock {
		env, err := loadProto[ateapi.Container](filepath.Join(p.templateDir, "bedrock-env.yaml"))
		if err != nil {
			return nil, err
		}
		c.Env = append(c.Env, env.Env...)
	}
	t.Metadata.Name = cfg.prefix() + t.Metadata.Name
	return t, nil
}
