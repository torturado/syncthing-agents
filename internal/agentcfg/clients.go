// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package agentcfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tailscale/hujson"

	"github.com/syncthing/syncthing/internal/agentcfg/jsonedit"
	"github.com/syncthing/syncthing/internal/agentcfg/model"
	"github.com/syncthing/syncthing/internal/agentcfg/spec"
)

// These clients discover shared skills directly. Only the MCP section
// needs translating, and each enclosing preferences file stays local.
type jsonClient struct {
	agent model.Agent
	path  string
}

func jsonClients(home string) []jsonClient {
	config := filepath.Join(home, ".config")
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		config = xdg
	}
	return []jsonClient{
		{model.Cursor, filepath.Join(home, ".cursor", "mcp.json")},
		{model.Droid, filepath.Join(home, ".factory", "mcp.json")},
		{model.Pi, filepath.Join(home, ".pi", "agent", "mcp.json")},
		{model.OpenCode, filepath.Join(config, "opencode", "opencode.json")},
	}
}

func (c jsonClient) paths() []string {
	if c.agent == model.OpenCode {
		return []string{c.path, c.path + "c"}
	}
	return []string{c.path}
}

func inspectClients(home string, desired spec.Spec) (model.Inventory, []model.FileEdit, error) {
	var inv model.Inventory
	var edits []model.FileEdit
	for _, c := range jsonClients(home) {
		info, err := os.Stat(filepath.Dir(c.path))
		if errors.Is(err, os.ErrNotExist) {
			inv.Absent = append(inv.Absent, c.agent)
			continue
		}
		if err != nil {
			return inv, nil, err
		}
		if !info.IsDir() {
			return inv, nil, fmt.Errorf("%s is not a directory", filepath.Dir(c.path))
		}
		var before []byte
		for _, path := range c.paths() {
			data, err := os.ReadFile(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return inv, nil, err
			}
			if before != nil {
				return inv, nil, errors.New("both opencode.json and opencode.jsonc exist; consolidate their global MCP configuration")
			}
			c.path, before = path, data
		}
		servers, edit, err := c.inspect(before, desired)
		if err != nil {
			return inv, nil, fmt.Errorf("%s: %w", c.path, err)
		}
		inv.MCPServers = append(inv.MCPServers, servers...)
		if edit != nil {
			edits = append(edits, *edit)
		}
	}
	return inv, edits, nil
}

type clientServer struct {
	URL         string
	Command     json.RawMessage
	Args        []string
	Headers     map[string]string
	Env         map[string]string
	Environment map[string]string
	Enabled     *bool
	Disabled    bool
}

var (
	cursorVariable   = regexp.MustCompile(`\$\{env:([A-Za-z_][A-Za-z0-9_]*)\}`)
	openCodeVariable = regexp.MustCompile(`\{env:([A-Za-z_][A-Za-z0-9_]*)\}`)
)

func (c jsonClient) server(name string, entry clientServer) (model.MCPServer, error) {
	s := model.MCPServer{
		Agent: c.agent, Name: name, Scope: "user", Source: c.path,
		URL: entry.URL, Args: entry.Args,
		Enabled: !entry.Disabled && (entry.Enabled == nil || *entry.Enabled),
	}
	if len(entry.Command) > 0 {
		if c.agent == model.OpenCode {
			var command []string
			if err := json.Unmarshal(entry.Command, &command); err != nil || len(command) == 0 {
				return s, errors.New("expected a non-empty command array")
			}
			s.Command, s.Args = command[0], command[1:]
		} else if err := json.Unmarshal(entry.Command, &s.Command); err != nil {
			return s, errors.New("expected a command string")
		}
	}
	env := entry.Env
	if c.agent == model.OpenCode {
		env = entry.Environment
	}
	add := func(kind model.FieldKind, key, value string) {
		// A spec-style reference left in these files is sent literally.
		// Keep it distinct from the client's native interpolation syntax.
		if (c.agent == model.Cursor || c.agent == model.OpenCode) && model.EnvRef.MatchString(value) {
			s.Fields = append(s.Fields, model.Field{Kind: kind, Name: key, Path: name + "." + string(kind) + "." + key, Literal: true})
			return
		}
		switch c.agent {
		case model.Cursor:
			value = cursorVariable.ReplaceAllString(value, "$${$1}")
		case model.OpenCode:
			value = openCodeVariable.ReplaceAllString(value, "$${$1}")
		}
		s.Fields = append(s.Fields, model.NewField(kind, key, name+"."+string(kind)+"."+key, value))
	}
	for key, value := range env {
		add(model.EnvField, key, value)
	}
	for key, value := range entry.Headers {
		add(model.HeaderField, key, value)
	}
	return s, nil
}

func (c jsonClient) render(server spec.Server) (jsonedit.Object, error) {
	values := func(in map[string]string) map[string]string {
		out := maps.Clone(in)
		for key, value := range in {
			switch c.agent {
			case model.Cursor:
				out[key] = model.EnvRef.ReplaceAllString(value, "$${env:$1}")
			case model.OpenCode:
				out[key] = model.EnvRef.ReplaceAllString(value, "{env:$1}")
			}
		}
		return out
	}
	entry := map[string]any{}
	switch {
	case server.URL != "":
		entry["url"] = server.URL
		if len(server.Headers) > 0 {
			entry["headers"] = values(server.Headers)
		}
		switch c.agent {
		case model.OpenCode:
			entry["type"] = "remote"
		case model.Droid:
			entry["type"] = "http"
		}
	case c.agent == model.OpenCode:
		entry["type"] = "local"
		entry["command"] = append([]string{server.Command}, server.Args...)
		if len(server.Env) > 0 {
			entry["environment"] = values(server.Env)
		}
	default:
		entry["command"] = server.Command
		if len(server.Args) > 0 {
			entry["args"] = server.Args
		}
		if len(server.Env) > 0 {
			entry["env"] = values(server.Env)
		}
	}
	raw, err := jsonedit.Marshal(entry)
	if err != nil {
		return nil, err
	}
	return jsonedit.Parse(raw)
}

// childObject creates a missing section in the in-memory document.
// Reject a conflicting shape before planning any writes.
func childObject(parent *hujson.Value, key string) (*hujson.Value, error) {
	obj, ok := parent.Value.(*hujson.Object)
	if !ok {
		return nil, errors.New("expected a configuration object")
	}
	if child := parent.Find("/" + key); child != nil {
		if child.Value.Kind() != '{' {
			return nil, fmt.Errorf("expected an object for %s", key)
		}
		return child, nil
	}
	obj.Members = append(obj.Members, hujson.ObjectMember{Name: hujson.Value{Value: hujson.String(key)}, Value: hujson.Value{Value: &hujson.Object{}}})
	return &obj.Members[len(obj.Members)-1].Value, nil
}

func (c jsonClient) section(doc *hujson.Value) (*hujson.Value, error) {
	if c.agent != model.OpenCode {
		return childObject(doc, "mcpServers")
	}
	mcp, err := childObject(doc, "mcp")
	if err != nil {
		return nil, err
	}
	// Older OpenCode versions store server names directly under mcp.
	obj, ok := mcp.Value.(*hujson.Object)
	if !ok {
		return nil, errors.New("expected an OpenCode MCP object")
	}
	if len(obj.Members) > 0 && mcp.Find("/servers") == nil && mcp.Find("/timeout") == nil {
		return mcp, nil
	}
	for _, member := range obj.Members {
		key, ok := member.Name.Value.(hujson.Literal)
		if !ok || key.String() != "servers" && key.String() != "timeout" {
			return nil, errors.New("mixed OpenCode MCP schemas; move flat entries under mcp.servers")
		}
	}
	return childObject(mcp, "servers")
}

// Inspect the same snapshot used for planning, including disabled entries.
func (c jsonClient) inspect(before []byte, desired spec.Spec) ([]model.MCPServer, *model.FileEdit, error) {
	data := before
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte("{}")
	}
	doc, err := hujson.Parse(data)
	if err != nil || c.agent != model.OpenCode && !doc.IsStandard() {
		return nil, nil, errors.New("invalid configuration object")
	}
	section, err := c.section(&doc)
	if err != nil {
		return nil, nil, err
	}
	standard := section.Clone()
	standard.Standardize()
	current := standard.Pack()
	var entries map[string]clientServer
	if err := json.Unmarshal(current, &entries); err != nil {
		return nil, nil, errors.New("invalid MCP server fields")
	}
	var servers []model.MCPServer
	enabled := map[string]bool{}
	for name, entry := range entries {
		s, err := c.server(name, entry)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", name, err)
		}
		servers = append(servers, s)
		enabled[name] = s.Enabled
	}
	want := map[string]jsonedit.Object{}
	for name, server := range desired.MCPServers {
		if !server.AppliesTo(c.agent) {
			continue
		}
		if err := c.validate(name, server, want); err != nil {
			return nil, nil, err
		}
		want[name], err = c.render(server)
		if err != nil {
			return nil, nil, err
		}
	}
	reconcile := jsonedit.Servers{
		Want: want, Add: true,
		OwnedKeys: []string{"type", "url", "command", "args", "env", "environment", "headers", "enabled", "disabled"},
		Owned: func(name string) bool {
			_, declared := want[name]
			return declared || enabled[name]
		},
	}
	next, changes, err := reconcile.Reconcile(current)
	if err != nil || len(changes) == 0 {
		return servers, nil, err
	}
	replacement, err := hujson.Parse(next)
	if err != nil {
		return nil, nil, err
	}
	section.Value = replacement.Value
	doc.Format()
	return servers, &model.FileEdit{Path: c.path, Before: before, After: doc.Pack(), Changes: changes}, nil
}

var piName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func (c jsonClient) validate(name string, server spec.Server, seen map[string]jsonedit.Object) error {
	if c.agent == model.Pi {
		if !piName.MatchString(name) {
			return fmt.Errorf("%s: Pi server names allow only letters, digits, underscores and hyphens", name)
		}
		for other := range seen {
			if strings.ReplaceAll(name, "-", "_") == strings.ReplaceAll(other, "-", "_") {
				return fmt.Errorf("server names %s and %s collide in Pi", name, other)
			}
		}
	}
	if model.EnvRef.MatchString(server.URL) || model.EnvRef.MatchString(server.Command) || slices.ContainsFunc(server.Args, model.EnvRef.MatchString) {
		return fmt.Errorf("%s: use variable references only in headers and env for %s", name, c.agent)
	}
	for _, fields := range []map[string]string{server.Headers, server.Env} {
		for _, value := range fields {
			if c.agent == model.Pi && strings.HasPrefix(value, "!") {
				return fmt.Errorf("%s: Pi interprets a leading ! as a command", name)
			}
			for _, ref := range model.EnvRef.FindAllString(value, -1) {
				if strings.Contains(ref, ":-") {
					return fmt.Errorf("%s: %s requires variable references without defaults", name, c.agent)
				}
			}
		}
	}
	return nil
}
