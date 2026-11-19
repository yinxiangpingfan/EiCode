//go:build tools

// package tools 固定 go-tui 代码生成器及其间接依赖,防止 go mod tidy 剪掉。
package tools

import (
	_ "github.com/grindlemire/go-tui/cmd/tui"
	_ "github.com/grindlemire/go-tui/internal/tuigen"
)
