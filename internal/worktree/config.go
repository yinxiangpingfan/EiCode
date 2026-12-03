package worktree

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultStaleDays 惰性过期清理的默认天数。
	DefaultStaleDays = 7
	// DefaultPostCreateTimeout 单条 post_create 命令的默认超时。
	DefaultPostCreateTimeout = 60 * time.Second
	// MaxPostCreateTimeout 单条 post_create 命令的超时上限。
	MaxPostCreateTimeout = 600 * time.Second
)

// PostCreateCmd 描述一条 Worktree 创建后的初始化命令。
type PostCreateCmd struct {
	Cmd     string
	Timeout time.Duration
}

// MergedConfig 表示合并两层 worktree.yaml 后的最终生效配置。
type MergedConfig struct {
	Copy       []string
	Symlink    []string
	PostCreate []PostCreateCmd
	StaleDays  int
}

type rawConfig struct {
	Copy       []string        `yaml:"copy"`
	Symlink    []string        `yaml:"symlink"`
	PostCreate []rawPostCreate `yaml:"post_create"`
	Cleanup    *rawCleanup     `yaml:"cleanup"`
}

type rawPostCreate struct {
	Cmd     string `yaml:"cmd"`
	Timeout string `yaml:"timeout"`
}

type rawCleanup struct {
	StaleDays *int `yaml:"stale_days"`
}

type parsedLayer struct {
	copyList   []string
	symlink    []string
	postCreate []PostCreateCmd
	staleDays  *int
}

// LoadConfig 加载并合并用户级与项目级 worktree.yaml。
// 任一层解析或校验失败时整份跳过出错文件、保留另一有效层，并将错误原因写入 warnings。
// 项目级 post_create 仅在 trusted=true 时参与；未信任且配置了项目级 post_create 时附一条提示。
func LoadConfig(userPath, projectPath string, trusted bool) (MergedConfig, []string) {
	var warnings []string
	out := MergedConfig{StaleDays: DefaultStaleDays}

	var userLayer, projLayer *parsedLayer
	if userPath != "" {
		l, err := loadLayerFile(userPath)
		if err != nil {
			warnings = append(warnings, err.Error())
		} else {
			userLayer = l
		}
	}
	if projectPath != "" {
		l, err := loadLayerFile(projectPath)
		if err != nil {
			warnings = append(warnings, err.Error())
		} else {
			projLayer = l
		}
	}

	out.Copy = mergeUnique(sliceOf(userLayer, func(l *parsedLayer) []string { return l.copyList }),
		sliceOf(projLayer, func(l *parsedLayer) []string { return l.copyList }))
	out.Symlink = mergeUnique(sliceOf(userLayer, func(l *parsedLayer) []string { return l.symlink }),
		sliceOf(projLayer, func(l *parsedLayer) []string { return l.symlink }))

	if userLayer != nil && userLayer.staleDays != nil {
		out.StaleDays = *userLayer.staleDays
	}
	if projLayer != nil && projLayer.staleDays != nil {
		out.StaleDays = *projLayer.staleDays
	}

	if userLayer != nil {
		out.PostCreate = append(out.PostCreate, userLayer.postCreate...)
	}
	if projLayer != nil && len(projLayer.postCreate) > 0 {
		if trusted {
			out.PostCreate = append(out.PostCreate, projLayer.postCreate...)
		} else {
			warnings = append(warnings, "项目未信任，已跳过 .eicode/worktree.yaml 中的 post_create 命令（可执行 /trust 启用）")
		}
	}
	return out, warnings
}

func sliceOf(l *parsedLayer, get func(*parsedLayer) []string) []string {
	if l == nil {
		return nil
	}
	return get(l)
}

func mergeUnique(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var out []string
	for _, list := range [][]string{a, b} {
		for _, item := range list {
			if !seen[item] {
				seen[item] = true
				out = append(out, item)
			}
		}
	}
	return out
}

func loadLayerFile(path string) (*parsedLayer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取 %s 失败（已跳过）: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return &parsedLayer{}, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var raw rawConfig
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("解析 %s 失败（已整份跳过）: %w", path, err)
	}
	// 检查多余文档
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("解析 %s 失败（已整份跳过）: 不支持多文档 YAML", path)
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("解析 %s 失败（已整份跳过）: %w", path, err)
	}

	layer := &parsedLayer{}
	for i, p := range raw.Copy {
		clean, err := validateRelativeConfigPath(p)
		if err != nil {
			return nil, fmt.Errorf("校验 %s copy[%d] 失败（已整份跳过）: %w", path, i, err)
		}
		layer.copyList = append(layer.copyList, clean)
	}
	for i, p := range raw.Symlink {
		clean, err := validateRelativeConfigPath(p)
		if err != nil {
			return nil, fmt.Errorf("校验 %s symlink[%d] 失败（已整份跳过）: %w", path, i, err)
		}
		layer.symlink = append(layer.symlink, clean)
	}
	for i, pc := range raw.PostCreate {
		cmdStr := strings.TrimSpace(pc.Cmd)
		if cmdStr == "" {
			return nil, fmt.Errorf("校验 %s post_create[%d] 失败（已整份跳过）: cmd 不能为空", path, i)
		}
		d, err := parsePostCreateTimeout(pc.Timeout)
		if err != nil {
			return nil, fmt.Errorf("校验 %s post_create[%d].timeout 失败（已整份跳过）: %w", path, i, err)
		}
		layer.postCreate = append(layer.postCreate, PostCreateCmd{Cmd: cmdStr, Timeout: d})
	}
	if raw.Cleanup != nil && raw.Cleanup.StaleDays != nil {
		if *raw.Cleanup.StaleDays < 0 {
			return nil, fmt.Errorf("校验 %s cleanup.stale_days 失败（已整份跳过）: 不能为负数", path)
		}
		v := *raw.Cleanup.StaleDays
		layer.staleDays = &v
	}
	return layer, nil
}

func validateRelativeConfigPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("路径不能为空")
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", errors.New("路径包含非法空字符")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("路径 %q 必须为相对路径", raw)
	}
	clean := filepath.Clean(trimmed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("路径 %q 越出仓库目录", raw)
	}
	slash := filepath.ToSlash(clean)
	if slash == ".git" || strings.HasPrefix(slash, ".git/") ||
		slash == managedRelDir || strings.HasPrefix(slash, managedRelDir+"/") {
		return "", fmt.Errorf("路径 %q 指向受保护目录，禁止复制或链接", raw)
	}
	return clean, nil
}

func parsePostCreateTimeout(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultPostCreateTimeout, nil
	}
	var d time.Duration
	if secs, err := strconv.Atoi(s); err == nil {
		d = time.Duration(secs) * time.Second
	} else {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return 0, fmt.Errorf("无效超时 %q: %w", raw, err)
		}
		d = parsed
	}
	if d <= 0 || d > MaxPostCreateTimeout {
		return 0, fmt.Errorf("超时 %s 超出合法范围 (0, %s]", d, MaxPostCreateTimeout)
	}
	return d, nil
}
