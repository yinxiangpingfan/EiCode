package skill

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

const (
	maxDocumentBytes = 128 << 10
	maxSchemaBytes   = 64 << 10
	maxScriptBytes   = 128 << 10
)

var errNoPackageEntry = errors.New("directory has no SKILL.md")

func (e entry) read(root *os.Root) (*Definition, error) {
	if e.Source == builtinSource {
		f, err := builtins.Open(e.Path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		data, err := readBounded(f, maxDocumentBytes)
		if err != nil {
			return nil, err
		}
		return parseDefinition(e.Info, data, nil)
	}
	if root == nil {
		var err error
		root, err = openSkillRoot(e.dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
	}
	if dir, file := filepath.Split(e.rel); dir != "" {
		pkg, err := openChildRoot(root, filepath.Dir(e.rel))
		if err != nil {
			return nil, err
		}
		defer pkg.Close()
		data, err := readRegular(pkg, file, maxDocumentBytes)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errNoPackageEntry
		}
		if err != nil {
			return nil, err
		}
		return parseDefinition(e.Info, data, pkg)
	}
	data, err := readRegular(root, e.rel, maxDocumentBytes)
	if err != nil {
		return nil, err
	}
	return parseDefinition(e.Info, data, nil)
}

func readTool(pkg *os.Root, name string, spec toolSpec) (Tool, error) {
	schema, err := readAsset(pkg, string(spec.Schema), maxSchemaBytes)
	if err != nil {
		return Tool{}, fmt.Errorf("schema: %w", err)
	}
	var parsed jsonschema.Schema
	if !bytes.HasPrefix(bytes.TrimSpace(schema), []byte("{")) {
		return Tool{}, errors.New("schema must be a JSON object")
	}
	if err := json.Unmarshal(schema, &parsed); err != nil {
		return Tool{}, fmt.Errorf("invalid JSON schema: %w", err)
	}
	if _, err := parsed.Resolve(nil); err != nil {
		return Tool{}, fmt.Errorf("invalid JSON schema: %w", err)
	}
	script, err := readAsset(pkg, string(spec.Script), maxScriptBytes)
	if err != nil {
		return Tool{}, fmt.Errorf("script: %w", err)
	}
	if !utf8.Valid(script) || len(bytes.TrimSpace(script)) == 0 || bytes.IndexByte(script, 0) >= 0 {
		return Tool{}, errors.New("script must be non-empty UTF-8 text without NUL bytes")
	}
	description := string(spec.Description)
	if description == "" {
		description = parsed.Description
	}
	return Tool{
		Name: name, Path: filepath.Join(pkg.Name(), filepath.FromSlash(string(spec.Script))),
		Script: string(script), Schema: schema, Description: description,
	}, nil
}

func readAsset(pkg *os.Root, path string, max int64) ([]byte, error) {
	// Asset paths are portable slash-separated paths, not OS paths or URLs.
	if path == "." || !fs.ValidPath(path) || strings.ContainsAny(path, "\\:\x00") {
		return nil, fmt.Errorf("unsafe asset path %q", path)
	}
	rel, err := filepath.Localize(path)
	if err != nil {
		return nil, fmt.Errorf("unsafe asset path %q: %w", path, err)
	}
	root := pkg
	parts := strings.Split(rel, string(os.PathSeparator))
	for _, part := range parts[:len(parts)-1] {
		next, err := openChildRoot(root, part)
		if root != pkg {
			root.Close()
		}
		if err != nil {
			return nil, err
		}
		root = next
	}
	if root != pkg {
		defer root.Close()
	}
	return readRegular(root, parts[len(parts)-1], max)
}

func openSkillRoot(path string) (*os.Root, error) {
	return openDir(path, os.Lstat, os.OpenRoot)
}

func openChildRoot(parent *os.Root, name string) (*os.Root, error) {
	return openDir(name, parent.Lstat, parent.OpenRoot)
}

func openDir(name string, lstat func(string) (os.FileInfo, error), open func(string) (*os.Root, error)) (*os.Root, error) {
	info, err := lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory (symlinks are not allowed)", name)
	}
	root, err := open(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err == nil && os.SameFile(info, opened) {
		return root, nil
	}
	root.Close()
	return nil, fmt.Errorf("directory %q changed while opening it", name)
}

func readRegular(root *os.Root, name string, max int64) ([]byte, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file (symlinks are not allowed)", name)
	}
	if info.Size() > max {
		return nil, fmt.Errorf("%q exceeds %d bytes", name, max)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("file %q changed while opening it", name)
	}
	data, err := readBounded(f, max)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", name, err)
	}
	return data, nil
}

func readBounded(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("file exceeds %d bytes", max)
	}
	return data, nil
}
