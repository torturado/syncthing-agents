// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package antigravity

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/syncthing/syncthing/internal/agentcfg/jsonedit"
	"github.com/syncthing/syncthing/internal/agentcfg/model"
	"github.com/syncthing/syncthing/internal/agentcfg/spec"
)

// ownedKeys are the keys of a server entry that render writes, plus those it
// replaces: url, which serverUrl supersedes, and disabled, since a declared
// server must run.
var ownedKeys = []string{"serverUrl", "url", "headers", "command", "args", "env", "disabled"}

// Plan computes the edits that bring Antigravity to the spec: the servers
// in ~/.gemini/config/mcp_config.json, the shared skills path in skills.json,
// the hooks in hooks.json and the gateway environment file. Other keys of a server entry, such as
// timeoutSeconds or enabledTools, are kept.
//
// Antigravity does not expand ${VAR}, so the values are written from lookup,
// the environment apply runs in. A declared server with a variable lookup
// does not know is left as it is, and so is a disabled server the spec does
// not declare, as check does not report it.
func Plan(home string, desired spec.Spec, inv model.Inventory, lookup func(string) (string, bool)) ([]model.FileEdit, error) {
	if slices.Contains(inv.Absent, model.Antigravity) {
		return nil, nil
	}
	paths := PathsFor(home)
	want := map[string]jsonedit.Object{}
	unresolved := map[string]bool{}
	for name, server := range desired.MCPServers {
		if !server.AppliesTo(model.Antigravity) {
			continue
		}
		expanded, missing := server.Expand(lookup)
		if len(missing) > 0 {
			unresolved[name] = true
			continue
		}
		entry, err := render(expanded)
		if err != nil {
			return nil, err
		}
		want[name] = entry
	}
	enabled := func(name string) bool {
		return slices.ContainsFunc(inv.MCPServers, func(s model.MCPServer) bool {
			return s.Agent == model.Antigravity && s.Scope == "user" && s.Name == name && s.Enabled
		})
	}
	servers := jsonedit.Servers{
		Want: want, OwnedKeys: ownedKeys, Add: true,
		Owned: func(name string) bool {
			_, declared := want[name]
			return declared || !unresolved[name] && enabled(name)
		},
	}
	var edits []model.FileEdit
	edit, err := jsonedit.EditKey(paths.MCPConfig, "mcpServers", servers.Reconcile)
	if err != nil {
		return nil, err
	}
	if edit != nil {
		// Antigravity requires expanded credentials even when the previous
		// file was an empty, world-readable template.
		edit.Mode = 0o600
		edits = append(edits, *edit)
	}
	skills, err := PlanSkills(home)
	if err != nil {
		return nil, err
	}
	if skills != nil {
		edits = append(edits, *skills)
	}

	before, err := os.ReadFile(paths.Hooks)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	after, removed, err := jsonedit.FilterNamedHooks(before, func(command string) bool {
		return slices.Contains(desired.Hooks[model.Antigravity], command)
	})
	if err != nil {
		return nil, err
	}
	if len(removed) > 0 {
		hooksEdit := model.FileEdit{Path: paths.Hooks, Before: before, After: after}
		for _, hook := range removed {
			hooksEdit.Changes = append(hooksEdit.Changes, "remove hook "+hook)
		}
		edits = append(edits, hooksEdit)
	}

	gatewayEdit, _, err := planGateway(paths.GatewayEnv, desired.Gateway, lookup)
	if err != nil {
		return nil, err
	}
	if gatewayEdit != nil {
		edits = append(edits, *gatewayEdit)
	}
	return edits, nil
}

// PlanSkills registers the shared collection alongside Antigravity's native
// skills. Existing entries can have filters, so never add another entry
// for the same directory, even when it uses a different spelling.
func PlanSkills(home string) (*model.FileEdit, error) {
	shared := filepath.Join(home, ".agents", "skills")
	info, err := os.Lstat(shared)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.IsDir() {
		return nil, nil //nolint:nilnil // no shared directory
	}
	if err != nil {
		return nil, err
	}
	paths := PathsFor(home)
	if native, err := os.Stat(paths.SkillsDir); err == nil && os.SameFile(info, native) {
		return nil, nil //nolint:nilnil // native directory already links to the collection
	}
	return jsonedit.EditKey(paths.SkillsConfig, "entries", func(current json.RawMessage) (json.RawMessage, []string, error) {
		var entries []json.RawMessage
		if current != nil {
			if err := json.Unmarshal(current, &entries); err != nil {
				return nil, nil, err
			}
		}
		base := filepath.Dir(paths.SkillsConfig)
		for _, raw := range entries {
			var entry struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(raw, &entry); err != nil {
				return nil, nil, err
			}
			if entry.Path == "" {
				return nil, nil, errors.New("missing skills entry path")
			}
			path := entry.Path
			if !filepath.IsAbs(path) {
				path = filepath.Join(base, path)
			}
			if existing, err := os.Stat(path); err == nil && os.SameFile(info, existing) {
				return current, nil, nil
			}
		}
		// A client may link this file into a separate profile, changing
		// the directory against which it resolves relative paths.
		entry, err := jsonedit.Marshal(map[string]string{"path": shared})
		if err != nil {
			return nil, nil, err
		}
		value, err := jsonedit.Marshal(append(entries, entry))
		return value, []string{"add the shared skills directory to Antigravity"}, err
	})
}

// render is an expanded spec server as an mcp_config.json entry.
func render(s spec.Server) (jsonedit.Object, error) {
	entry := jsonedit.Object{}
	var errs []error
	add := func(key string, value any) {
		raw, err := jsonedit.Marshal(value)
		entry = entry.Set(key, raw)
		errs = append(errs, err)
	}
	if s.URL != "" {
		add("serverUrl", s.URL)
		if len(s.Headers) > 0 {
			add("headers", s.Headers)
		}
		return entry, errors.Join(errs...)
	}
	add("command", s.Command)
	if len(s.Args) > 0 {
		add("args", s.Args)
	}
	if len(s.Env) > 0 {
		add("env", s.Env)
	}
	return entry, errors.Join(errs...)
}
