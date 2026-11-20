// tools_bash.go bash 工具:bash -c 命令串,合并输出 + exit code。
package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	bashDefaultTimeoutMS = 120_000
	bashMinTimeoutMS     = 1_000
	bashMaxTimeoutMS     = 600_000
	bashWaitDelay        = 250 * time.Millisecond
)

type bashArgs struct {
	Command   string `json:"command"`
	TimeoutMS *int   `json:"timeout_ms"`
}

func newBashTool(r *Registry) Tool {
	const schema = `{
	"type": "object",
	"properties": {
		"command":    {"type": "string", "description": "Shell command to run with bash -c; pipes, redirection and globs work"},
		"timeout_ms": {"type": "integer", "description": "Timeout in milliseconds (default 120000, max 600000)"}
	},
	"required": ["command"],
	"additionalProperties": false
}`
	return Tool{
		Name:        "bash",
		Description: "Run a shell command with bash -c in the working directory (environment inherited, stdout and stderr merged, exit code appended). Long-running commands are killed at the timeout. Non-zero exit codes are reported in the output so you can inspect build/test errors.",
		Schema:      json.RawMessage(schema),
		Destructive: true,
		Validate: func(args json.RawMessage) error {
			var a bashArgs
			if err := decode("bash", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Command) == "" {
				return fmt.Errorf("bash: command must not be empty")
			}
			if a.TimeoutMS != nil {
				if *a.TimeoutMS < bashMinTimeoutMS || *a.TimeoutMS > bashMaxTimeoutMS {
					return fmt.Errorf("bash: timeout_ms must be between %d and %d", bashMinTimeoutMS, bashMaxTimeoutMS)
				}
			}
			return nil
		},
		Execute: func(ctx context.Context, args json.RawMessage) (Output, error) {
			var a bashArgs
			_ = json.Unmarshal(args, &a)
			timeout := time.Duration(bashDefaultTimeoutMS) * time.Millisecond
			if a.TimeoutMS != nil {
				timeout = time.Duration(*a.TimeoutMS) * time.Millisecond
			}
			cctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			start := time.Now()
			cmd := exec.CommandContext(cctx, "bash", "-c", a.Command)
			cmd.Dir = r.Cwd()
			cmd.WaitDelay = bashWaitDelay
			configureBashCancellation(cmd)
			var buf bytes.Buffer
			cmd.Stdout = &buf
			cmd.Stderr = &buf
			runErr := cmd.Run()
			elapsed := time.Since(start).Milliseconds()

			var sb strings.Builder
			sb.Write(buf.Bytes())
			if buf.Len() > 0 {
				sb.WriteByte('\n')
			}
			switch {
			case runErr == nil:
				sb.WriteString("[exit 0]")
			case cctx.Err() == context.DeadlineExceeded:
				sb.WriteString(fmt.Sprintf("[timeout: killed after %dms]", elapsed))
			case cctx.Err() == context.Canceled:
				sb.WriteString(fmt.Sprintf("[canceled after %dms]", elapsed))
			default:
				if exitErr, ok := runErr.(*exec.ExitError); ok {
					sb.WriteString(fmt.Sprintf("[exit %d]", exitErr.ExitCode()))
				} else {
					sb.WriteString(fmt.Sprintf("[error: %v]", runErr))
				}
			}
			return Output{Content: sb.String()}, nil
		},
	}
}
