// Copyright (C) 2026 The Syncthing Authors.
//
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this file,
// You can obtain one at https://mozilla.org/MPL/2.0/.

package agentcfg

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/syncthing/syncthing/internal/agentcfg/antigravity"
	"github.com/syncthing/syncthing/internal/agentcfg/claude"
	"github.com/syncthing/syncthing/internal/agentcfg/codex"
	"github.com/syncthing/syncthing/internal/agentcfg/model"
	"github.com/syncthing/syncthing/internal/agentcfg/spec"
	stfs "github.com/syncthing/syncthing/lib/fs"
	"github.com/syncthing/syncthing/lib/ignore"
)

// Coverage describes what was checked, independent of how many findings
// there were. A missing client and a client with no servers are distinct.
type Coverage struct {
	Spec         string             `json:"spec_sha256"`
	Servers      map[Agent][]string `json:"enabled_servers"`
	Skills       map[string]string  `json:"skills"`
	Links        []string           `json:"skill_links"`
	Instructions map[string]string  `json:"instructions"`
}

func coverage(home string, desired spec.Spec, inv model.Inventory) (*Coverage, []Finding, error) {
	c := &Coverage{Spec: desired.Digest, Servers: map[Agent][]string{}, Skills: map[string]string{}, Links: []string{}, Instructions: map[string]string{}}
	for _, agent := range model.Agents {
		if !slices.Contains(inv.Absent, agent) {
			c.Servers[agent] = []string{}
		}
	}
	for _, s := range inv.MCPServers {
		if s.Enabled {
			c.Servers[s.Agent] = append(c.Servers[s.Agent], s.Name)
		}
	}
	for agent, names := range c.Servers {
		slices.Sort(names)
		c.Servers[agent] = slices.Compact(names)
	}
	var findings []Finding
	for _, folder := range syncFolders(home, desired.Sync.Exclude) {
		matcher := ignore.New(stfs.NewFilesystem(stfs.FilesystemTypeBasic, folder.Path))
		if err := matcher.Parse(strings.NewReader(strings.Join(folder.Ignore, "\n")), ".stignore"); err != nil {
			return nil, nil, err
		}
		name := map[string]string{"agents": "AGENTS.md", "claude": "CLAUDE.md", "codex": "AGENTS.md", "gemini": "GEMINI.md"}[folder.Name]
		if !matcher.Match(name).IsIgnored() {
			path := filepath.Join(folder.Path, name)
			digest, err := instructionDigest(path)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, nil, err
			}
			if digest != "" {
				c.Instructions[folder.Name] = digest
			}
		}
		if folder.Name == "agents" && !matcher.Match("skills").IsIgnored() {
			if err := c.skills(folder.Path, matcher); err != nil {
				return nil, nil, err
			}
		}
	}
	if len(c.Skills)+len(c.Links) > 0 {
		link, err := claudeSkillLink(home)
		if err != nil {
			return nil, nil, err
		}
		if link != nil {
			findings = append(findings, Finding{Agent: model.Claude, Severity: Error, Rule: "skill-path", Source: link.Path, Location: "skills", Message: link.Changes[0]})
		}
	}
	return c, findings, nil
}

// An instruction link is compared by destination. The shared AGENTS.md
// it normally points to is fingerprinted separately.
func instructionDigest(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("link:%x", sha256.Sum256([]byte(filepath.ToSlash(target)))), nil
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular instruction file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return digestFile(f)
}

func digestFile(f *os.File) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Inventory definitions, not an arbitrary checkout or dependency tree
// under each skill. Never follow a skill symlink into another directory.
func (c *Coverage) skills(dir string, matcher *ignore.Matcher) error {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	// WalkDir follows its starting path even when that path is a link.
	info, err := root.Lstat("skills")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		c.Links = append(c.Links, "skills")
		return nil
	}
	return fs.WalkDir(root.FS(), "skills", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if matcher.Match(name).IsIgnored() {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if filepath.Dir(name) == "skills" || d.Name() == "SKILL.md" {
				c.Links = append(c.Links, strings.TrimPrefix(name, "skills/"))
			}
			return nil
		}
		if d.Name() != "SKILL.md" || !d.Type().IsRegular() {
			return nil
		}
		f, err := root.Open(filepath.FromSlash(name))
		if err != nil {
			return err
		}
		defer f.Close()
		digest, err := digestFile(f)
		if err != nil {
			return err
		}
		c.Skills[strings.TrimSuffix(strings.TrimPrefix(name, "skills/"), "/SKILL.md")] = digest
		return nil
	})
}

func instructionPaths(home string) []string {
	return []string{
		filepath.Join(home, ".agents", "AGENTS.md"),
		filepath.Join(claude.PathsFor(home).ConfigDir, "CLAUDE.md"),
		filepath.Join(codex.ConfigDir(home), "AGENTS.md"),
		filepath.Join(antigravity.PathsFor(home).Dir, "GEMINI.md"),
		filepath.Join(claude.PathsFor(home).ConfigDir, "skills"),
		filepath.Join(home, ".agents", "skills"),
	}
}

// Claude discovers personal skills in its own directory. A missing
// directory can be linked atomically. Keep any existing local collection.
func claudeSkillLink(home string) (*model.FileEdit, error) {
	shared := filepath.Join(home, ".agents", "skills")
	info, err := os.Lstat(shared)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		return nil, nil //nolint:nilnil // no shared skills directory
	}
	if err != nil {
		return nil, err
	}
	dir := claude.PathsFor(home).ConfigDir
	dest := filepath.Join(dir, "skills")
	edit := &model.FileEdit{Path: dest}
	_, err = os.Lstat(dest)
	if errors.Is(err, fs.ErrNotExist) {
		edit.LinkTarget = shared
		edit.Changes = []string{"link Claude skills to the shared skills directory"}
		return edit, nil
	}
	if err != nil {
		return nil, err
	}
	if existing, err := os.Stat(dest); err == nil && os.SameFile(info, existing) {
		return nil, nil //nolint:nilnil // already linked
	}
	edit.Changes = []string{"Claude uses a separate skills directory; reconcile its contents with the shared skills before linking it"}
	return edit, nil
}
