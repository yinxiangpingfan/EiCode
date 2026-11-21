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

	"eicode/internal/prompts"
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
	return Tool{
		Name:            "bash",
		Description:     prompts.BashDescription,
		Plan:            true,
		PlanDescription: prompts.BashPlanDescription,
		Schema: objectSchema(map[string]parameterSpec{
			"command":    {Type: "string", Description: prompts.BashCommand},
			"timeout_ms": {Type: "integer", Description: prompts.BashTimeout},
		}, "command"),
		Destructive: true,
		Validate: func(args json.RawMessage) error {
			var a bashArgs
			if err := decode("bash", args, &a); err != nil {
				return err
			}
			if strings.TrimSpace(a.Command) == "" {
				return fmt.Errorf(prompts.BashEmptyCommand)
			}
			if a.TimeoutMS != nil {
				if *a.TimeoutMS < bashMinTimeoutMS || *a.TimeoutMS > bashMaxTimeoutMS {
					return fmt.Errorf(prompts.BashInvalidTimeout, bashMinTimeoutMS, bashMaxTimeoutMS)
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
				sb.WriteString(fmt.Sprintf(prompts.BashExit, 0))
			case cctx.Err() == context.DeadlineExceeded:
				sb.WriteString(fmt.Sprintf(prompts.BashTimedOut, elapsed))
			case cctx.Err() == context.Canceled:
				sb.WriteString(fmt.Sprintf(prompts.BashCanceled, elapsed))
			default:
				if exitErr, ok := runErr.(*exec.ExitError); ok {
					sb.WriteString(fmt.Sprintf(prompts.BashExit, exitErr.ExitCode()))
				} else {
					sb.WriteString(fmt.Sprintf(prompts.BashFailed, runErr))
				}
			}
			return Output{Content: sb.String(), Interrupted: runErr != nil && ctx.Err() != nil}, nil
		},
	}
}
