// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

// Package t3code reads and writes the MCP servers that T3 Code gives every
// agent session it starts, kept under mcpServers in the T3 server's
// ~/.t3/userdata/settings.json.
//
// Only that key is agentcfg's. The rest of settings.json belongs to the
// machine (provider instances and their binary paths, device hosts,
// preferences), so ~/.t3 is not a synced folder. Servers a project's own
// overrides add (projectSettingsOverrides) are out of scope, like workspace
// configuration elsewhere.
package t3code

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/syncthing/syncthing/internal/agentcfg/jsonedit"
	"github.com/syncthing/syncthing/internal/agentcfg/model"
	"github.com/syncthing/syncthing/internal/agentcfg/spec"
)

// Paths are the T3 Code files read for a home directory.
type Paths struct {
	// Dir is ~/.t3/userdata, the state directory of a T3 server that runs
	// with the default base directory.
	Dir      string
	Settings string
}

func PathsFor(home string) Paths {
	dir := filepath.Join(home, ".t3", "userdata")
	return Paths{Dir: dir, Settings: filepath.Join(dir, "settings.json")}
}

// Installed reports whether a T3 server has run on the machine.
func Installed(home string) bool {
	info, err := os.Stat(PathsFor(home).Dir)
	return err == nil && info.IsDir()
}

// WatchPaths are the files whose changes can change the inventory.
func WatchPaths(home string) []string {
	return []string{PathsFor(home).Settings}
}

// variable is an environment variable or HTTP header. A sensitive value lives
// in T3's secret store, and the file holds it empty.
type variable struct {
	Name      string `json:"name"`
	Value     string `json:"value"`
	Sensitive bool   `json:"sensitive"`
}

type transport struct {
	Type    string     `json:"type"`
	URL     string     `json:"url"`
	Headers []variable `json:"headers"`
	Command string     `json:"command"`
	Args    []string   `json:"args"`
	Env     []variable `json:"env"`
	// OAuth is a client the user registered with the server. It is not in
	// the spec, so apply keeps the one a server already has.
	OAuth json.RawMessage `json:"oauth,omitempty"`
}

type mcpServer struct {
	// Enabled is a pointer because T3 treats a missing key as true.
	Enabled   *bool     `json:"enabled"`
	Transport transport `json:"transport"`
}

type settings struct {
	MCPServers map[string]mcpServer `json:"mcpServers"`
}

func Inventory(home string) (model.Inventory, error) {
	var inv model.Inventory
	if !Installed(home) {
		inv.Absent = []model.Agent{model.T3Code}
		return inv, nil
	}
	path := PathsFor(home).Settings
	file, err := read(path)
	if err != nil {
		return inv, err
	}
	for name, entry := range file.MCPServers {
		t := entry.Transport
		server := model.MCPServer{
			Agent: model.T3Code, Name: name, Scope: "user", Source: path,
			Enabled: entry.Enabled == nil || *entry.Enabled,
		}
		base := "mcpServers." + name + ".transport"
		switch t.Type {
		case "http":
			server.URL = t.URL
			for _, header := range t.Headers {
				server.Fields = append(server.Fields, field(model.HeaderField, base+".headers.", header))
			}
		case "stdio":
			server.Command, server.Args = t.Command, t.Args
			for _, env := range t.Env {
				server.Fields = append(server.Fields, field(model.EnvField, base+".env.", env))
			}
		}
		inv.MCPServers = append(inv.MCPServers, server)
	}
	return inv, nil
}

// field classifies a variable. A sensitive one is kept in T3's secret store,
// not in the file, so it is neither written there nor a reference.
func field(kind model.FieldKind, pathPrefix string, v variable) model.Field {
	f := model.NewField(kind, v.Name, pathPrefix+v.Name, v.Value)
	if v.Sensitive {
		f.Literal = false
	}
	return f
}

func read(path string) (settings, error) {
	var file settings
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(bytes.TrimSpace(data)) == 0 {
		return file, nil
	}
	if err != nil {
		return file, err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return file, fmt.Errorf("%s: %w", path, err)
	}
	return file, nil
}

// ownedKeys are the keys of a server entry that render writes. T3 keeps no
// other keys on an entry.
var ownedKeys = []string{"enabled", "transport"}

// Plan computes the edit that brings the mcpServers of settings.json to the
// spec. T3 expands ${VAR} itself when it starts a session, so references are
// written as they are. Every other key of settings.json is kept, and so is a
// disabled server the spec does not declare, as check does not report it.
func Plan(home string, desired spec.Spec, inv model.Inventory) ([]model.FileEdit, error) {
	if slices.Contains(inv.Absent, model.T3Code) {
		return nil, nil
	}
	path := PathsFor(home).Settings
	current, err := read(path)
	if err != nil {
		return nil, err
	}
	want := map[string]jsonedit.Object{}
	for name, server := range desired.MCPServers {
		if !server.AppliesTo(model.T3Code) {
			continue
		}
		entry, err := render(server, current.MCPServers[name].Transport.OAuth)
		if err != nil {
			return nil, err
		}
		want[name] = entry
	}
	enabled := func(name string) bool {
		return slices.ContainsFunc(inv.MCPServers, func(s model.MCPServer) bool {
			return s.Agent == model.T3Code && s.Name == name && s.Enabled
		})
	}
	servers := jsonedit.Servers{
		Want: want, OwnedKeys: ownedKeys, Add: true,
		Owned: func(name string) bool {
			_, declared := want[name]
			return declared || enabled(name)
		},
	}
	edit, err := jsonedit.EditKey(path, "mcpServers", servers.Reconcile)
	if err != nil || edit == nil {
		return nil, err
	}
	return []model.FileEdit{*edit}, nil
}

// render is a spec server as a settings.json entry, with the OAuth client the
// server already has, if any.
func render(s spec.Server, oauth json.RawMessage) (jsonedit.Object, error) {
	variables := func(values map[string]string) []variable {
		list := []variable{}
		for name, value := range values {
			list = append(list, variable{Name: name, Value: value})
		}
		slices.SortFunc(list, func(a, b variable) int { return cmp.Compare(a.Name, b.Name) })
		return list
	}
	t := jsonedit.Object{}
	var errs []error
	add := func(key string, value any) {
		raw, err := jsonedit.Marshal(value)
		t = t.Set(key, raw)
		errs = append(errs, err)
	}
	if s.URL != "" {
		add("type", "http")
		add("url", s.URL)
		add("headers", variables(s.Headers))
		if len(oauth) > 0 {
			t = t.Set("oauth", oauth)
		}
	} else {
		args := s.Args
		if args == nil {
			args = []string{}
		}
		add("type", "stdio")
		add("command", s.Command)
		add("args", args)
		add("env", variables(s.Env))
	}
	transportJSON, err := jsonedit.Marshal(t)
	errs = append(errs, err)
	entry := jsonedit.Object{}.Set("enabled", json.RawMessage("true")).Set("transport", transportJSON)
	return entry, errors.Join(errs...)
}
