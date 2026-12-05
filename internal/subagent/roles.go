package subagent

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"eicode/internal/perm"
	"gopkg.in/yaml.v3"
)

// Role is the validated snapshot of a role definition. A nil Allow inherits
// the caller's tool set; a non-nil empty Allow selects no tools.
type Role struct {
	Name, Description, Body, Model, Mode string
	MaxTurns                             int
	Allow, Deny                          []string
	BackgroundWrite                      bool
}

//go:embed builtin/*.md
var builtinRoles embed.FS

const maxRoleBytes = 128 << 10

var roleName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// LoadRoles applies project > user > builtin > plugin precedence. The paths
// are role directories, not configuration roots. Blank paths disable a source
// (in particular, a caller must pass a blank project path for untrusted projects).
// Sources contain Markdown files or directories with a ROLE.md entry.
func LoadRoles(projectDir, userDir, pluginDir string, verification bool) (map[string]Role, []error) {
	roles := make(map[string]Role)
	var problems []error
	loadDir := func(dir string) {
		if dir == "" {
			return
		}
		root, err := openDirectory(dir, os.Lstat, os.OpenRoot, 0)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				problems = append(problems, fmt.Errorf("open role directory %s: %w", dir, err))
			}
			return
		}
		defer root.Close()
		defs, errs := scanRoles(root.FS(), ".", func(name string) (io.ReadCloser, error) {
			if parent := filepath.Dir(name); parent != "." {
				child, err := openDirectory(parent, root.Lstat, root.OpenRoot, 0)
				if err != nil {
					return nil, err
				}
				defer child.Close()
				return openRegular(child, filepath.Base(name), 0)
			}
			return openRegular(root, name, 0)
		}, true, true)
		for _, err := range errs {
			problems = append(problems, fmt.Errorf("%s: %w", dir, err))
		}
		maps.Copy(roles, defs)
	}
	loadDir(pluginDir)
	defs, errs := scanRoles(builtinRoles, "builtin", func(name string) (io.ReadCloser, error) {
		return builtinRoles.Open("builtin/" + name)
	}, false, verification)
	maps.Copy(roles, defs)
	problems = append(problems, errs...)
	loadDir(userDir)
	loadDir(projectDir)
	return roles, problems
}

func scanRoles(tree fs.FS, dir string, open func(string) (io.ReadCloser, error), packages, verification bool) (map[string]Role, []error) {
	entries, err := fs.ReadDir(tree, dir)
	if err != nil {
		return nil, []error{fmt.Errorf("list roles: %w", err)}
	}
	roles, seen := make(map[string]Role), make(map[string]string)
	var problems []error
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case packages && entry.IsDir():
			name = filepath.Join(name, "ROLE.md")
		case filepath.Ext(name) != ".md" || (!verification && name == "verify.md"):
			continue
		}
		role, err := readRole(open, name)
		if err != nil {
			if !(entry.IsDir() && errors.Is(err, fs.ErrNotExist)) {
				problems = append(problems, fmt.Errorf("load role %s: %w", name, err))
			}
			continue
		}
		if first, ok := seen[role.Name]; ok {
			delete(roles, role.Name)
			problems = append(problems, fmt.Errorf("duplicate role %q in %s and %s", role.Name, first, name))
			continue
		}
		seen[role.Name], roles[role.Name] = name, role
	}
	return roles, problems
}

func readRole(open func(string) (io.ReadCloser, error), name string) (Role, error) {
	f, err := open(name)
	if err != nil {
		return Role{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxRoleBytes+1))
	if err != nil {
		return Role{}, err
	}
	if len(b) > maxRoleBytes {
		return Role{}, fmt.Errorf("role document exceeds %d bytes", maxRoleBytes)
	}
	return parseRole(string(b))
}

func roleFrontmatter(data string) (string, string, error) {
	if !utf8.ValidString(data) || strings.ContainsRune(data, 0) {
		return "", "", errors.New("expected UTF-8 text without NUL bytes")
	}
	data = strings.TrimPrefix(data, "\ufeff")
	first, rest, _ := strings.Cut(data, "\n")
	if strings.TrimRight(first, " \t\r") != "---" {
		return "", "", errors.New("missing YAML frontmatter")
	}
	for offset := 0; offset < len(rest); {
		line, body, more := strings.Cut(rest[offset:], "\n")
		if strings.TrimRight(line, " \t\r") == "---" {
			return rest[:offset], body, nil
		}
		if !more {
			break
		}
		offset += len(line) + 1
	}
	return "", "", errors.New("unterminated YAML frontmatter")
}

func parseRole(data string) (Role, error) {
	header, body, err := roleFrontmatter(data)
	if err != nil {
		return Role{}, err
	}
	dec := yaml.NewDecoder(strings.NewReader(header))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return Role{}, fmt.Errorf("invalid frontmatter: %w", err)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || dec.Decode(new(yaml.Node)) != io.EOF {
		return Role{}, errors.New("frontmatter must be a single YAML mapping")
	}
	role := Role{Body: body}
	seen := make(map[string]bool)
	fields := doc.Content[0].Content
	for i := 0; i < len(fields); i += 2 {
		key, value := fields[i], fields[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" {
			return Role{}, fmt.Errorf("line %d: expected a field name", key.Line)
		}
		name := strings.ReplaceAll(key.Value, "_", "-")
		switch name {
		case "allowed-tools":
			name = "allow"
		case "denied-tools":
			name = "deny"
		}
		if seen[name] {
			return Role{}, fmt.Errorf("line %d: duplicate field %q", key.Line, name)
		}
		seen[name] = true
		switch name {
		case "name", "description", "model", "mode":
			var s string
			s, err = roleString(value)
			if err == nil {
				switch name {
				case "name":
					role.Name = s
				case "description":
					role.Description = s
				case "model":
					role.Model = s
				case "mode":
					role.Mode = s
				}
			}
		case "allow":
			role.Allow, err = roleTools(value)
		case "deny":
			role.Deny, err = roleTools(value)
		case "max-turns":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!int" || value.Decode(&role.MaxTurns) != nil || role.MaxTurns <= 0 {
				err = errors.New("expected a positive integer")
			}
		case "background-write":
			if value.Kind != yaml.ScalarNode || value.Tag != "!!bool" || value.Decode(&role.BackgroundWrite) != nil {
				err = errors.New("expected a boolean")
			}
		default:
			err = errors.New("unknown field")
		}
		if err != nil {
			return Role{}, fmt.Errorf("line %d: %s: %w", key.Line, key.Value, err)
		}
	}
	if len(role.Name) > 64 || !roleName.MatchString(role.Name) {
		return Role{}, fmt.Errorf("invalid role name %q: use up to 64 lowercase letters, digits, and single hyphens between words", role.Name)
	}
	if role.Description == "" || strings.TrimSpace(role.Body) == "" {
		return Role{}, errors.New("role description and Markdown instructions are required")
	}
	if role.Mode != "" {
		if _, ok := perm.ParseMode(role.Mode); !ok {
			return Role{}, fmt.Errorf("invalid role mode %q", role.Mode)
		}
	}
	return role, nil
}

func roleString(value *yaml.Node) (string, error) {
	if value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
		return "", errors.New("expected a string")
	}
	return strings.TrimSpace(value.Value), nil
}

func roleTools(value *yaml.Node) ([]string, error) {
	if value.Kind != yaml.SequenceNode {
		return nil, errors.New("expected a list of tool names")
	}
	names := make([]string, 0, len(value.Content))
	seen := make(map[string]bool)
	for _, item := range value.Content {
		name, err := roleString(item)
		if err != nil || name == "" {
			return nil, fmt.Errorf("line %d: tool name must be a non-empty string", item.Line)
		}
		if seen[name] {
			return nil, fmt.Errorf("line %d: duplicate tool %q", item.Line, name)
		}
		seen[name] = true
		names = append(names, name)
	}
	return names, nil
}
