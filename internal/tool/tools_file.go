// tools_file.go read / write / edit 三个文件工具。
// edit 的唯一匹配语义:0 或 ≥2 处匹配即报错(带行号清单),错误回灌给 LLM。
package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"
)

const (
	readDefaultLimit   = 2000
	readMaxLimit       = 5000
	readPathLabelBytes = 1024
)

type readArgs struct {
	Path   string `json:"path"`
	Offset *int   `json:"offset"`
	Limit  *int   `json:"limit"`
}

func newReadTool(r *Registry) Tool {
	const schema = `{
	"type": "object",
	"properties": {
		"path":   {"type": "string", "description": "File path, relative to the working directory or absolute"},
		"offset": {"type": "integer", "description": "1-based line number to start reading from"},
		"limit":  {"type": "integer", "description": "Maximum number of lines to return (default 2000, max 5000)"}
	},
	"required": ["path"],
	"additionalProperties": false
}`
	return Tool{
		Name:        "read",
		Description: "Read a text file with 1-based line numbers. Each page is at most 50 KiB and defaults to 2000 lines. Continue with the offset printed at the end. If the first line alone exceeds the byte budget, it is shown as a marked preview. Returns an error for missing or binary files.",
		Schema:      json.RawMessage(schema),
		CanParallel: true,
		ReadOnly:    true,
		Validate: func(args json.RawMessage) error {
			var a readArgs
			if err := decode("read", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Path) == "" {
				return fmt.Errorf("read: path must not be empty")
			}
			if a.Offset != nil && *a.Offset < 1 {
				return fmt.Errorf("read: offset must be >= 1 (1-based line numbers)")
			}
			if a.Limit != nil {
				if *a.Limit < 1 {
					return fmt.Errorf("read: limit must be >= 1")
				}
				if *a.Limit > readMaxLimit {
					return fmt.Errorf("read: limit must be <= %d", readMaxLimit)
				}
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a readArgs
			_ = json.Unmarshal(args, &a) // Validate 已保证
			data, err := os.ReadFile(r.resolvePath(a.Path))
			if err != nil {
				return Output{}, fmt.Errorf("read %s failed: %v (check the path with glob first)", a.Path, err)
			}
			if isBinary(data) {
				return Output{}, fmt.Errorf("read %s failed: binary file (contains NUL bytes)", a.Path)
			}
			lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n"), "\n")
			if len(lines) == 1 && lines[0] == "" {
				lines = nil
			}
			offset := 1
			if a.Offset != nil {
				offset = *a.Offset
			}
			limit := readDefaultLimit
			if a.Limit != nil {
				limit = *a.Limit
			}
			return Output{Content: readPage(a.Path, lines, offset, limit)}, nil
		},
	}
}

func readPage(path string, lines []string, offset, limit int) string {
	if len(path) > readPathLabelBytes {
		path = utf8Prefix(path, readPathLabelBytes-3) + "..."
	}
	total := len(lines)
	if offset > total {
		return fmt.Sprintf("[%s: empty output; file has %d line(s), offset %d is past the end]", path, total, offset)
	}
	end := offset - 1 + min(limit, total-offset+1)
	footer := func(last int) string {
		label := fmt.Sprintf("[%s: lines %d-%d of %d", path, offset, last, total)
		if last == total {
			return label + "]"
		}
		return label + fmt.Sprintf("; use offset=%d to continue]", last+1)
	}

	// Reserve the longest possible footer so the registry never cuts the page.
	footerBytes := len(footer(end))
	if end == total && offset < total {
		footerBytes = max(footerBytes, len(footer(total-1)))
	}
	bodyLimit := MaxResultBytes - footerBytes
	var body strings.Builder
	last := offset - 1
	for i := offset - 1; i < end; i++ {
		prefix := fmt.Sprintf("%6d\t", i+1)
		room := bodyLimit - body.Len() - len(prefix) - 1
		if len(lines[i]) > room {
			if last < offset {
				const marker = " ... [line truncated]"
				return prefix + utf8Prefix(lines[i], room-len(marker)) + marker + "\n" + footer(i+1)
			}
			break
		}
		body.WriteString(prefix)
		body.WriteString(lines[i])
		body.WriteByte('\n')
		last = i + 1
	}
	body.WriteString(footer(last))
	return body.String()
}

func utf8Prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

type writeArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func newWriteTool(r *Registry) Tool {
	const schema = `{
	"type": "object",
	"properties": {
		"path":    {"type": "string", "description": "File path, relative to the working directory or absolute; parent directories are created automatically"},
		"content": {"type": "string", "description": "Full new content of the file (overwrites existing content)"}
	},
	"required": ["path", "content"],
	"additionalProperties": false
}`
	return Tool{
		Name:        "write",
		Description: "Write a file, replacing its entire content (parent directories are created automatically). Use for new files or full rewrites; for small targeted changes to an existing file prefer edit.",
		Schema:      json.RawMessage(schema),
		Destructive: true,
		Validate: func(args json.RawMessage) error {
			var a writeArgs
			if err := decode("write", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Path) == "" {
				return fmt.Errorf("write: path must not be empty")
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a writeArgs
			_ = json.Unmarshal(args, &a)
			p := r.resolvePath(a.Path)
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				return Output{}, fmt.Errorf("write %s failed: path is a directory", a.Path)
			}
			if err := os.MkdirAll(dirOf(p), 0o755); err != nil {
				return Output{}, fmt.Errorf("write %s failed: %v", a.Path, err)
			}
			if err := os.WriteFile(p, []byte(a.Content), 0o644); err != nil {
				return Output{}, fmt.Errorf("write %s failed: %v", a.Path, err)
			}
			return Output{Content: fmt.Sprintf("Wrote %s (%d bytes, %d line(s)).", a.Path, len(a.Content), strings.Count(a.Content, "\n")+1)}, nil
		},
	}
}

type editArgs struct {
	Path    string `json:"path"`
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

type editChange struct {
	text string
	diff string
	line int
}

func applyEdit(data []byte, oldText, newText, path string) (editChange, error) {
	crlf := bytes.Contains(data, []byte("\r\n"))
	norm := strings.ReplaceAll(string(data), "\r\n", "\n")
	oldN := strings.ReplaceAll(oldText, "\r\n", "\n")
	newN := strings.ReplaceAll(newText, "\r\n", "\n")

	var lineNos []int
	count := strings.Count(norm, oldN)
	if count == 0 {
		return editChange{}, fmt.Errorf("edit %s failed: old_text not found. It must match the file exactly, including whitespace and indentation. Read the file first and copy the exact text (a common cause is outdated content after another edit).", path)
	}
	if count > 1 {
		pos := 0
		for {
			idx := strings.Index(norm[pos:], oldN)
			if idx < 0 {
				break
			}
			at := pos + idx
			lineNos = append(lineNos, 1+strings.Count(norm[:at], "\n"))
			pos = at + len(oldN)
		}
		return editChange{}, fmt.Errorf("edit %s failed: old_text is not unique — found %d occurrences (starting at line(s) %s). Include more surrounding context lines in old_text so that it matches exactly once.", path, count, joinInts(lineNos, ", "))
	}
	at := strings.Index(norm, oldN)
	lineNo := 1 + strings.Count(norm[:at], "\n")
	end := at + len(oldN)
	diff, err := replacementDiff(path, norm, at, end, newN)
	if err != nil {
		return editChange{}, fmt.Errorf("edit %s failed to generate diff: %w", path, err)
	}
	out := norm[:at] + newN + norm[end:]
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	return editChange{text: out, diff: diff, line: lineNo}, nil
}

func newEditTool(r *Registry) Tool {
	const schema = `{
	"type": "object",
	"properties": {
		"path":     {"type": "string", "description": "File path, relative to the working directory or absolute"},
		"old_text": {"type": "string", "description": "Exact text to replace; must occur exactly once in the file (include surrounding lines if needed to make it unique)"},
		"new_text": {"type": "string", "description": "Replacement text"}
	},
	"required": ["path", "old_text", "new_text"],
	"additionalProperties": false
}`
	return Tool{
		Name:        "edit",
		Description: "Edit a file by replacing one exact text match. old_text must match the file content exactly (whitespace included) and occur exactly once: zero matches or multiple matches return an error listing the match count and line numbers — extend old_text with surrounding context to make it unique. Prefer edit over write for targeted changes.",
		Schema:      json.RawMessage(schema),
		Destructive: true,
		Validate: func(args json.RawMessage) error {
			var a editArgs
			if err := decode("edit", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Path) == "" {
				return fmt.Errorf("edit: path must not be empty")
			}
			if a.OldText == "" {
				return fmt.Errorf("edit: old_text must not be empty (to create a file use write)")
			}
			if a.OldText == a.NewText {
				return fmt.Errorf("edit: old_text and new_text are identical, nothing to apply")
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a editArgs
			_ = json.Unmarshal(args, &a)
			p := r.resolvePath(a.Path)
			data, err := os.ReadFile(p)
			if err != nil {
				return Output{}, fmt.Errorf("edit %s failed: %v (read the file first to confirm its content)", a.Path, err)
			}
			change, err := applyEdit(data, a.OldText, a.NewText, a.Path)
			if err != nil {
				return Output{}, err
			}
			if err := os.WriteFile(p, []byte(change.text), 0o644); err != nil {
				return Output{}, fmt.Errorf("edit %s failed: %v", a.Path, err)
			}
			return Output{
				Content: fmt.Sprintf("Replaced 1 occurrence in %s at line %d (%d -> %d bytes).", a.Path, change.line, len(a.OldText), len(a.NewText)),
				Diff:    change.diff,
			}, nil
		},
	}
}

// isBinary 简化二进制判定:前 8KB 含 NUL 即视为二进制。
func isBinary(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(data[:n], 0) >= 0
}

func dirOf(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' || p[i] == '\\' {
			return p[:i]
		}
	}
	return "."
}

func joinInts(ns []int, sep string) string {
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = fmt.Sprintf("%d", n)
	}
	return strings.Join(parts, sep)
}

// decode 参数解码统一报错。
func decode(name string, args json.RawMessage, v any) error {
	if err := json.Unmarshal(args, v); err != nil {
		return fmt.Errorf("%s: invalid arguments (%v) — check the parameter types against the tool schema", name, err)
	}
	return nil
}
