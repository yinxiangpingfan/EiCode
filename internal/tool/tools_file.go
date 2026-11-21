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

	"eicode/internal/prompts"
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
	return Tool{
		Name:        "read",
		Plan:        true,
		Description: prompts.ReadDescription,
		Schema: objectSchema(map[string]parameterSpec{
			"path":   {Type: "string", Description: prompts.FilePath},
			"offset": {Type: "integer", Description: prompts.ReadOffset},
			"limit":  {Type: "integer", Description: prompts.ReadLimit},
		}, "path"),
		CanParallel: true,
		ReadOnly:    true,
		Validate: func(args json.RawMessage) error {
			var a readArgs
			if err := decode("read", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Path) == "" {
				return fmt.Errorf(prompts.ReadEmptyPath)
			}
			if a.Offset != nil && *a.Offset < 1 {
				return fmt.Errorf(prompts.ReadInvalidOffset)
			}
			if a.Limit != nil {
				if *a.Limit < 1 {
					return fmt.Errorf(prompts.ReadInvalidLimit)
				}
				if *a.Limit > readMaxLimit {
					return fmt.Errorf(prompts.ReadLimitExceeded, readMaxLimit)
				}
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a readArgs
			_ = json.Unmarshal(args, &a) // Validate 已保证
			data, err := os.ReadFile(r.resolvePath(a.Path))
			if err != nil {
				return Output{}, fmt.Errorf(prompts.ReadFailed, a.Path, err)
			}
			if isBinary(data) {
				return Output{}, fmt.Errorf(prompts.ReadBinary, a.Path)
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
		return fmt.Sprintf(prompts.ReadPastEnd, path, total, offset)
	}
	end := offset - 1 + min(limit, total-offset+1)
	footer := func(last int) string {
		label := fmt.Sprintf(prompts.ReadPageRange, path, offset, last, total)
		if last == total {
			return label + "]"
		}
		return label + fmt.Sprintf(prompts.ReadContinue, last+1)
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
				const marker = prompts.ReadLineTruncated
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
	return Tool{
		Name:        "write",
		Description: prompts.WriteDescription,
		Schema: objectSchema(map[string]parameterSpec{
			"path":    {Type: "string", Description: prompts.WritePath},
			"content": {Type: "string", Description: prompts.WriteContent},
		}, "path", "content"),
		Destructive: true,
		Validate: func(args json.RawMessage) error {
			var a writeArgs
			if err := decode("write", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Path) == "" {
				return fmt.Errorf(prompts.WriteEmptyPath)
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a writeArgs
			_ = json.Unmarshal(args, &a)
			p := r.resolvePath(a.Path)
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				return Output{}, fmt.Errorf(prompts.WriteDirectory, a.Path)
			}
			if err := os.MkdirAll(dirOf(p), 0o755); err != nil {
				return Output{}, fmt.Errorf(prompts.WriteFailed, a.Path, err)
			}
			if err := os.WriteFile(p, []byte(a.Content), 0o644); err != nil {
				return Output{}, fmt.Errorf(prompts.WriteFailed, a.Path, err)
			}
			return Output{Content: fmt.Sprintf(prompts.WriteSuccess, a.Path, len(a.Content), strings.Count(a.Content, "\n")+1)}, nil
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
		return editChange{}, fmt.Errorf(prompts.EditNotFound, path)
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
		return editChange{}, fmt.Errorf(prompts.EditNotUnique, path, count, joinInts(lineNos, ", "))
	}
	at := strings.Index(norm, oldN)
	lineNo := 1 + strings.Count(norm[:at], "\n")
	end := at + len(oldN)
	diff, err := replacementDiff(path, norm, at, end, newN)
	if err != nil {
		return editChange{}, fmt.Errorf(prompts.EditDiffFailed, path, err)
	}
	out := norm[:at] + newN + norm[end:]
	if crlf {
		out = strings.ReplaceAll(out, "\n", "\r\n")
	}
	return editChange{text: out, diff: diff, line: lineNo}, nil
}

func newEditTool(r *Registry) Tool {
	return Tool{
		Name:        "edit",
		Description: prompts.EditDescription,
		Schema: objectSchema(map[string]parameterSpec{
			"path":     {Type: "string", Description: prompts.FilePath},
			"old_text": {Type: "string", Description: prompts.EditOldText},
			"new_text": {Type: "string", Description: prompts.EditNewText},
		}, "path", "old_text", "new_text"),
		Destructive: true,
		Validate: func(args json.RawMessage) error {
			var a editArgs
			if err := decode("edit", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Path) == "" {
				return fmt.Errorf(prompts.EditEmptyPath)
			}
			if a.OldText == "" {
				return fmt.Errorf(prompts.EditEmptyOldText)
			}
			if a.OldText == a.NewText {
				return fmt.Errorf(prompts.EditIdentical)
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a editArgs
			_ = json.Unmarshal(args, &a)
			p := r.resolvePath(a.Path)
			data, err := os.ReadFile(p)
			if err != nil {
				return Output{}, fmt.Errorf(prompts.EditReadFailed, a.Path, err)
			}
			change, err := applyEdit(data, a.OldText, a.NewText, a.Path)
			if err != nil {
				return Output{}, err
			}
			if err := os.WriteFile(p, []byte(change.text), 0o644); err != nil {
				return Output{}, fmt.Errorf(prompts.EditWriteFailed, a.Path, err)
			}
			return Output{
				Content: fmt.Sprintf(prompts.EditSuccess, a.Path, change.line, len(a.OldText), len(a.NewText)),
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
		return fmt.Errorf(prompts.ToolInvalidArgs, name, err)
	}
	return nil
}
