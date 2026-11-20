// tools_search.go glob / grep 两个搜索工具,共享 .gitignore 感知的遍历。
package tool

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const (
	searchMaxResults = 200
	grepMaxFileBytes = 10 << 20 // 超大文件跳过内容搜索
)

type globArgs struct {
	Pattern string `json:"pattern"`
}

func newGlobTool(r *Registry) Tool {
	const schema = `{
	"type": "object",
	"properties": {
		"pattern": {"type": "string", "description": "Glob pattern relative to the working directory, e.g. \"*.go\" (top level), \"**/*.go\" (recursive), \"internal/*/SPEC.md\""}
	},
	"required": ["pattern"],
	"additionalProperties": false
}`
	return Tool{
		Name:        "glob",
		Description: "Find files by glob pattern, respecting .gitignore (use ** for recursive matching, e.g. \"**/*.go\"). Returns matching paths relative to the working directory, capped at 200 results. Use grep to search file contents.",
		Schema:      json.RawMessage(schema),
		CanParallel: true,
		ReadOnly:    true,
		Validate: func(args json.RawMessage) error {
			var a globArgs
			if err := decode("glob", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Pattern) == "" {
				return fmt.Errorf("glob: pattern must not be empty")
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a globArgs
			_ = json.Unmarshal(args, &a)
			re, err := compileGlob(a.Pattern)
			if err != nil {
				return Output{}, fmt.Errorf("glob: invalid pattern %q: %v", a.Pattern, err)
			}
			var matches []string
			total := 0
			werr := walkFiles(r.Cwd(), func(rel string) {
				total++
				if re.MatchString(rel) {
					matches = append(matches, rel)
				}
			})
			if werr != nil {
				return Output{}, fmt.Errorf("glob: walk failed: %v", werr)
			}
			sort.Strings(matches)
			if len(matches) == 0 {
				return Output{Content: "No files matched."}, nil
			}
			shown := matches
			footer := ""
			if len(shown) > searchMaxResults {
				shown = shown[:searchMaxResults]
				footer = fmt.Sprintf("\n[showing %d of %d matches]", searchMaxResults, len(matches))
			}
			return Output{Content: strings.Join(shown, "\n") + footer}, nil
		},
	}
}

type grepArgs struct {
	Pattern string  `json:"pattern"`
	Path    *string `json:"path"`
}

func newGrepTool(r *Registry) Tool {
	const schema = `{
	"type": "object",
	"properties": {
		"pattern": {"type": "string", "description": "Go regular expression (RE2 syntax) to search for"},
		"path":    {"type": "string", "description": "File or directory to search (default: the working directory)"}
	},
	"required": ["pattern"],
	"additionalProperties": false
}`
	return Tool{
		Name:        "grep",
		Description: "Search file contents with a regular expression (RE2). Output lines are formatted file:line:text; binary files and paths ignored by .gitignore are skipped. Results are capped at 200 matches. Use glob to find files by name.",
		Schema:      json.RawMessage(schema),
		CanParallel: true,
		ReadOnly:    true,
		Validate: func(args json.RawMessage) error {
			var a grepArgs
			if err := decode("grep", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Pattern) == "" {
				return fmt.Errorf("grep: pattern must not be empty")
			}
			if _, err := regexp.Compile(a.Pattern); err != nil {
				return fmt.Errorf("grep: invalid regular expression %q: %v", a.Pattern, err)
			}
			if a.Path != nil && strings.TrimSpace(*a.Path) == "" {
				return fmt.Errorf("grep: path, when given, must not be empty")
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a grepArgs
			_ = json.Unmarshal(args, &a)
			re, err := regexp.Compile(a.Pattern)
			if err != nil {
				return Output{}, fmt.Errorf("grep: %v", err)
			}
			var results []string

			emit := func(rel string, line int, text string) bool { // false = 停止
				if len(results) >= searchMaxResults {
					return false
				}
				t := strings.TrimRight(text, "\r")
				if len(t) > 500 {
					t = t[:500] + "…"
				}
				results = append(results, fmt.Sprintf("%s:%d:%s", rel, line, t))
				return true
			}

			root := r.Cwd()
			if a.Path != nil {
				root = r.resolvePath(*a.Path)
			}
			info, err := os.Stat(root)
			if err != nil {
				return Output{}, fmt.Errorf("grep: %v", err)
			}
			capped := false
			if !info.IsDir() {
				capped = grepFile(root, filepath.Base(root), re, emit)
			} else {
				werr := walkFiles(root, func(rel string) {
					if !capped {
						capped = grepFile(filepath.Join(root, filepath.FromSlash(rel)), rel, re, emit)
					}
				})
				if werr != nil {
					return Output{}, fmt.Errorf("grep: walk failed: %v", werr)
				}
			}
			if len(results) == 0 {
				return Output{Content: "No matches."}, nil
			}
			out := strings.Join(results, "\n")
			if capped {
				out += fmt.Sprintf("\n[stopped after %d matches]", searchMaxResults)
			}
			return Output{Content: out}, nil
		},
	}
}

// grepFile returns true if a match was omitted because emit stopped accepting results.
func grepFile(absPath, rel string, re *regexp.Regexp, emit func(rel string, line int, text string) bool) bool {
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() || info.Size() > grepMaxFileBytes {
		return false
	}
	f, err := os.Open(absPath)
	if err != nil {
		return false
	}
	defer f.Close()

	br := bufio.NewReader(f)
	// 二进制探测:前 8KB 含 NUL 跳过
	head, _ := br.Peek(8192)
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	lineNo := 0
	scan := bufio.NewScanner(br)
	scan.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scan.Scan() {
		lineNo++
		if re.Match(scan.Bytes()) && !emit(rel, lineNo, scan.Text()) {
			return true
		}
	}
	return false
}
