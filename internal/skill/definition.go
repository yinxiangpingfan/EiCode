package skill

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

var (
	skillName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	localName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)
)

type text string

func (s *text) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		return fmt.Errorf("line %d: expected a string", n.Line)
	}
	*s = text(strings.TrimSpace(n.Value))
	return nil
}

type frontmatter struct {
	Name         text        `yaml:"name"`
	Description  text        `yaml:"description"`
	Mode         text        `yaml:"mode"`
	Context      yaml.Node   `yaml:"context"`
	Recent       yaml.Node   `yaml:"recent"`
	Model        text        `yaml:"model"`
	AllowedTools yaml.Node   `yaml:"allowed-tools"`
	Tools        []*toolSpec `yaml:"tools"`
}

type toolSpec struct {
	Name        text `yaml:"name"`
	Description text `yaml:"description"`
	Schema      text `yaml:"schema"`
	Script      text `yaml:"script"`
}

func parseDefinition(info Info, data []byte, pkg *os.Root) (*Definition, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("skill document is not UTF-8")
	}
	header, body, err := splitFrontmatter(string(data))
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(strings.NewReader(header))
	dec.KnownFields(true)
	var fm frontmatter
	if err := dec.Decode(&fm); err != nil {
		return nil, fmt.Errorf("invalid frontmatter: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("frontmatter must contain a single YAML mapping")
	}
	if !skillName.MatchString(string(fm.Name)) {
		return nil, fmt.Errorf("invalid skill name %q: use lowercase letters, digits, and single hyphens between words", fm.Name)
	}
	if fm.Description == "" {
		return nil, errors.New("skill description is required")
	}
	info.Name, info.Description = string(fm.Name), string(fm.Description)
	d := &Definition{Info: info, Body: body, Model: string(fm.Model)}
	if err := parseExecution(d, fm); err != nil {
		return nil, err
	}
	if fm.AllowedTools.Kind != 0 {
		if fm.AllowedTools.Kind != yaml.SequenceNode {
			return nil, errors.New("allowed-tools must be a list of tool names")
		}
		d.AllowedTools = make([]string, 0, len(fm.AllowedTools.Content))
		for _, node := range fm.AllowedTools.Content {
			var name text
			if err := name.UnmarshalYAML(node); err != nil || name == "" {
				return nil, fmt.Errorf("line %d: allowed-tools entries must be non-empty strings", node.Line)
			}
			d.AllowedTools = append(d.AllowedTools, string(name))
		}
	}
	if len(fm.Tools) == 0 {
		return d, nil
	}
	if pkg == nil {
		return nil, errors.New("tool assets require a directory Skill")
	}
	const maxTools = 32
	if len(fm.Tools) > maxTools {
		return nil, fmt.Errorf("a directory Skill may declare at most %d tools", maxTools)
	}
	seen := make(map[string]bool)
	for _, spec := range fm.Tools {
		if spec == nil || !localName.MatchString(string(spec.Name)) {
			return nil, errors.New("invalid or missing local tool name")
		}
		name := "skill__" + d.Name + "__" + string(spec.Name)
		if len(name) > 64 {
			return nil, fmt.Errorf("qualified tool name %q exceeds 64 bytes", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate tool %q", name)
		}
		seen[name] = true
		t, err := readTool(pkg, name, *spec)
		if err != nil {
			return nil, fmt.Errorf("tool %q: %w", name, err)
		}
		d.Tools = append(d.Tools, t)
	}
	return d, nil
}

func parseExecution(d *Definition, fm frontmatter) error {
	switch fm.Mode {
	case "", "shared":
		d.Mode = "shared"
	case "fork":
		d.Mode = "fork"
	default:
		return fmt.Errorf("invalid skill mode %q", fm.Mode)
	}

	d.Context = "none"
	if fm.Context.Kind != 0 {
		var value text
		if err := value.UnmarshalYAML(&fm.Context); err != nil {
			return fmt.Errorf("context: %w", err)
		}
		d.Context = string(value)
	}
	switch d.Context {
	case "none":
	case "summary", "recent":
		if d.Mode != "fork" {
			return fmt.Errorf("context: %s requires mode: fork", d.Context)
		}
	default:
		return fmt.Errorf("invalid skill context %q: expected none, summary, or recent", d.Context)
	}
	if d.Context == "recent" {
		if fm.Recent.Kind != yaml.ScalarNode || fm.Recent.Tag != "!!int" ||
			fm.Recent.Decode(&d.Recent) != nil || d.Recent < 1 || d.Recent > 100 {
			return errors.New("context: recent requires recent to be an integer from 1 to 100")
		}
	} else if fm.Recent.Kind != 0 {
		return errors.New("recent is only allowed with context: recent")
	}
	return nil
}

func splitFrontmatter(data string) (header, body string, err error) {
	data = strings.TrimPrefix(data, "\ufeff")
	first, rest, _ := strings.Cut(data, "\n")
	if !frontmatterDelimiter(first) {
		return "", "", errors.New("missing YAML frontmatter")
	}
	for offset := 0; offset < len(rest); {
		line, tail, more := strings.Cut(rest[offset:], "\n")
		if frontmatterDelimiter(line) {
			return rest[:offset], tail, nil
		}
		if !more {
			break
		}
		offset += len(line) + 1
	}
	return "", "", errors.New("unterminated YAML frontmatter")
}

func frontmatterDelimiter(line string) bool {
	return strings.TrimRight(line, " \t\r") == "---"
}
