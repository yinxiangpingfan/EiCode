// exec.go 三种动作的执行:command(bash -c,继承环境加 EICODE_*,超时杀进程组)、
// http(通知型 webhook,忽略响应)、inject(静态模板)。注入正文超 4 KiB 时截断并把全文
// 落到 SpillDir。任何失败只影响这一条运行记录(状态 failed),不影响判定(fail-open 由调用方保证)。
package hook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// runOutputKeep 运行记录里保留的 stdout/stderr 摘要上限。
const runOutputKeep = runOutputLimit

// runAction 执行一个动作,返回运行记录;注入正文进投递队列。
func (e *Engine) runAction(ctx context.Context, ev Event, c Context, r *rule, a *action, cwd string) Run {
	run := Run{RuleID: r.ID, Event: ev, Actions: a.Type}
	timeout := a.timeout(r, ev)
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	var text string
	switch a.Type {
	case actCommand:
		stdout, stderr, status, err := e.runCommand(actx, a, c, timeout, cwd)
		run.Status, run.Output = status, summarizeOutput(stdout, stderr)
		if err != nil {
			run.Output = clip(err.Error()+"\n"+run.Output, runOutputKeep)
		}
		if a.Inject && status == statusOK {
			text = strings.TrimSpace(stdout)
		}
	case actHTTP:
		code, err := e.runHTTP(actx, a, c)
		if err != nil {
			run.Status, run.Output = statusFailed, clip(err.Error(), runOutputKeep)
		} else {
			run.Status, run.Output = statusOK, fmt.Sprintf("HTTP %d", code)
		}
	case actInject:
		text = strings.TrimSpace(renderTemplate(a.Text, c, modePlain))
		run.Status, run.Output = statusOK, ""
	}
	run.ElapsedMS = time.Since(start).Milliseconds()
	if run.Status == statusOK && text != "" {
		e.enqueue(Reminder{RuleID: r.ID, Event: ev, Text: e.injectText(text)})
	}
	return run
}

// runCommand 跑 bash -c:cwd 为事件触发时快照的会话目录,环境继承并追加 EICODE_*,stdin 喂上下文 JSON。
// 超时或取消终止整个进程组;非零退出计 failed。
func (e *Engine) runCommand(ctx context.Context, a *action, c Context, timeout time.Duration, cwd string) (stdout, stderr string, status string, err error) {
	cmd := exec.CommandContext(ctx, "bash", "-c", renderTemplate(a.Command, c, modeShell))
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), envVars(c)...)
	cmd.Stdin = bytes.NewReader(buildStdin(c))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.WaitDelay = 250 * time.Millisecond
	configureCancel(cmd)
	runErr := cmd.Run()
	stdout, stderr = out.String(), errb.String()
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		return stdout, stderr, statusFailed, fmt.Errorf("超时(%s)", timeout)
	case ctx.Err() != nil:
		return stdout, stderr, statusFailed, errors.New("已取消")
	case runErr != nil:
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			return stdout, stderr, statusFailed, fmt.Errorf("退出码 %d", exitErr.ExitCode())
		}
		return stdout, stderr, statusFailed, runErr
	}
	return stdout, stderr, statusOK, nil
}

// runHTTP 发送 webhook:method 缺省 POST,url/headers/body 都是模板(body 的占位符按 JSON 转义),
// 响应只读状态码后就丢弃。
func (e *Engine) runHTTP(ctx context.Context, a *action, c Context) (int, error) {
	url := strings.TrimSpace(renderTemplate(a.URL, c, modePlain))
	if url == "" {
		return 0, errors.New("url 渲染后为空")
	}
	var body io.Reader
	if a.Body != "" {
		body = strings.NewReader(renderTemplate(a.Body, c, modeJSON))
	}
	req, err := http.NewRequestWithContext(ctx, a.Method, url, body)
	if err != nil {
		return 0, err
	}
	if a.Body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range a.Headers {
		req.Header.Set(k, renderTemplate(v, c, modePlain))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, nil
}

// injectText 注入正文:超过 4 KiB 截断,完整文本落到 SpillDir(配置了的话)并提示用 read 读。
func (e *Engine) injectText(text string) string {
	if len(text) <= injectLimit {
		return text
	}
	full := text
	cut := injectLimit
	for cut > 0 && !utf8Start(full[cut]) {
		cut--
	}
	text = full[:cut] + "\n…[truncated]"
	if e.opts.SpillDir == "" {
		return text
	}
	if err := os.MkdirAll(e.opts.SpillDir, 0o700); err == nil {
		name := filepath.Join(e.opts.SpillDir, fmt.Sprintf("hook-%d.txt", e.spillSeq.Add(1)))
		if err := os.WriteFile(name, []byte(full), 0o600); err == nil {
			text += "\n(完整内容已存:" + name + ",可用 read 读取)"
		}
	}
	return text
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

func summarizeOutput(stdout, stderr string) string {
	stdout, stderr = strings.TrimSpace(stdout), strings.TrimSpace(stderr)
	switch {
	case stdout == "" && stderr == "":
		return ""
	case stderr == "":
		return clip(stdout, runOutputKeep)
	case stdout == "":
		return clip("stderr: "+stderr, runOutputKeep)
	}
	return clip("stdout: "+stdout+"\nstderr: "+stderr, runOutputKeep)
}
