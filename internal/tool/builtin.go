// builtin.go 内置工具集装配:统一注册六个工具。
package tool

// Builtin 创建注册层并注册全部内置工具(read/write/edit/glob/grep/bash)。
func Builtin(cwd string) (*Registry, error) {
	r := NewRegistry(cwd)
	for _, t := range []Tool{
		newReadTool(r),
		newWriteTool(r),
		newEditTool(r),
		newGlobTool(r),
		newGrepTool(r),
		newBashTool(r),
	} {
		if err := r.Register(t); err != nil {
			return nil, err
		}
	}
	return r, nil
}
