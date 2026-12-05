// Package skill discovers and loads Skill definitions without executing them.
package skill

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

const (
	LoadToolName       = "load_skill"
	CommitToolName     = "skill_commit"
	ReviewDiffToolName = "review_diff"
)

const (
	builtinSource = "builtin"
	userSource    = "user"
	projectSource = "project"
	packageEntry  = "SKILL.md"
)

//go:embed builtin/*.md
var builtins embed.FS

// Info is the discovery metadata for a Skill.
type Info struct {
	Name, Description, Source, Path string
}

// Definition contains a freshly validated Skill and its asset contents.
type Definition struct {
	Info
	Body, Model   string
	Mode, Context string
	Recent        int
	AllowedTools  []string
	Tools         []Tool
}

// Tool holds a directory Skill's tool declaration and script snapshot.
type Tool struct {
	Name, Path, Script string
	Schema             json.RawMessage
	Description        string
}

type entry struct {
	Info
	dir, rel string
}

// Catalog holds the last valid discovery snapshot.
type Catalog struct {
	userDir string
	known   func(string) bool
	report  func(error)

	scanMu     sync.Mutex
	mu         sync.RWMutex
	projectDir string
	base       map[string]*entry
	entries    map[string]*entry
}

// New creates an empty catalog. known checks registered tools beyond the
// system Skill tools and a Skill's own packaged tools.
func New(userDir string, known func(string) bool, report func(error)) *Catalog {
	return &Catalog{userDir: userDir, known: known, report: report}
}

// Scan refreshes discovered Skills. An empty projectDir disables project discovery.
// A failed scan retains the last good snapshot, except for entries from a different project.
func (c *Catalog) Scan(projectDir string) error {
	c.scanMu.Lock()
	defer c.scanMu.Unlock()
	var pathErr error
	if projectDir != "" {
		projectDir, pathErr = filepath.Abs(projectDir)
	}
	c.mu.Lock()
	if c.projectDir != projectDir || pathErr != nil {
		c.projectDir = projectDir
		c.entries = c.base
	}
	c.mu.Unlock()
	if pathErr != nil {
		return fmt.Errorf("locate project skills: %w", pathErr)
	}
	base, err := c.scanBuiltins()
	if err != nil {
		return err
	}
	user, err := c.scanDir(c.userDir, userSource)
	if err != nil {
		return err
	}
	maps.Copy(base, user)
	project, err := c.scanDir(projectDir, projectSource)
	if err != nil {
		return err
	}
	entries := maps.Clone(base)
	maps.Copy(entries, project)
	c.mu.Lock()
	c.base, c.entries = base, entries
	c.mu.Unlock()
	return nil
}

// List returns a detached, name-sorted view of the current catalog.
func (c *Catalog) List() []Info {
	c.mu.RLock()
	defer c.mu.RUnlock()
	infos := make([]Info, 0, len(c.entries))
	for _, name := range slices.Sorted(maps.Keys(c.entries)) {
		infos = append(infos, c.entries[name].Info)
	}
	return infos
}

// Load rereads the indexed source, without falling back to another file if it changed.
func (c *Catalog) Load(name string) (*Definition, error) {
	c.mu.RLock()
	e := c.entries[name]
	c.mu.RUnlock()
	if e == nil {
		return nil, fmt.Errorf("unknown skill %q", name)
	}
	d, err := e.read(nil)
	if err != nil {
		return nil, fmt.Errorf("load skill %q from %s: %w", name, e.Path, err)
	}
	if d.Name != name {
		return nil, fmt.Errorf("skill %q at %s changed name to %q; rescan the catalog", name, e.Path, d.Name)
	}
	if err := c.checkTools(d); err != nil {
		return nil, err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.entries[name] != e {
		return nil, fmt.Errorf("catalog changed while loading skill %q; retry", name)
	}
	return d, nil
}

func (c *Catalog) scanBuiltins() (map[string]*entry, error) {
	paths, err := fs.Glob(builtins, "builtin/*.md")
	if err != nil {
		return nil, err
	}
	entries := make([]entry, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, entry{Info: Info{Source: builtinSource, Path: path}})
	}
	return c.scanEntries(entries, nil)
}

func (c *Catalog) scanDir(dir, source string) (map[string]*entry, error) {
	if dir == "" {
		return nil, nil
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		c.problem(fmt.Errorf("locate %s skills directory %s: %w", source, dir, err))
		return nil, nil
	}
	root, err := openSkillRoot(abs)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			c.problem(fmt.Errorf("open %s skills directory %s: %w", source, abs, err))
		}
		return nil, nil
	}
	defer root.Close()
	files, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		c.problem(fmt.Errorf("list %s skills directory %s: %w", source, abs, err))
		return nil, nil
	}
	var entries []entry
	for _, file := range files {
		rel := file.Name()
		switch {
		case file.Type()&fs.ModeSymlink != 0:
			c.problem(fmt.Errorf("skip symlink in %s skills: %s", source, filepath.Join(abs, rel)))
			continue
		case file.IsDir():
			rel = filepath.Join(rel, packageEntry)
		case filepath.Ext(rel) != ".md":
			continue
		}
		entries = append(entries, entry{
			Info: Info{Source: source, Path: filepath.Join(abs, rel)},
			dir:  abs,
			rel:  rel,
		})
	}
	return c.scanEntries(entries, root)
}

func (c *Catalog) scanEntries(entries []entry, root *os.Root) (map[string]*entry, error) {
	byName := make(map[string]*entry)
	toolErrors := make(map[string]error)
	for _, e := range entries {
		d, err := e.read(root)
		if err != nil {
			if !errors.Is(err, errNoPackageEntry) {
				c.problem(fmt.Errorf("skip %s skill at %s: %w", e.Source, e.Path, err))
			}
			continue
		}
		e.Info = d.Info
		if first := byName[e.Name]; first != nil {
			c.problem(fmt.Errorf("conflicting %s skill %q: %s and %s", e.Source, e.Name, first.Path, e.Path))
			delete(toolErrors, e.Name)
			continue
		}
		byName[e.Name] = &e
		toolErrors[e.Name] = c.checkTools(d)
	}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		err, unique := toolErrors[name]
		if !unique {
			delete(byName, name)
		} else if err != nil {
			return nil, err
		}
	}
	return byName, nil
}

func (c *Catalog) checkTools(d *Definition) error {
	var unknown []string
	for _, name := range d.AllowedTools {
		if name == LoadToolName || name == CommitToolName || name == ReviewDiffToolName ||
			slices.ContainsFunc(d.Tools, func(t Tool) bool { return t.Name == name }) ||
			(c.known != nil && c.known(name)) {
			continue
		}
		unknown = append(unknown, name)
	}
	if len(unknown) != 0 {
		return fmt.Errorf("skill %q at %s references unknown tools: %s", d.Name, d.Path, strings.Join(unknown, ", "))
	}
	return nil
}

func (c *Catalog) problem(err error) {
	if c.report != nil {
		c.report(err)
	}
}
