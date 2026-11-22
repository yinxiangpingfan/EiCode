// tools_bash_plan.go Plan 模式的受限 Bash:整条命令先校验后执行。
// 只放行白名单只读命令与普通管道;校验后的参数直接 exec 可信可执行文件,
// 不再把原始命令串交给 bash -c。该限制不是操作系统沙箱,也不扩展为路径策略。
package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"eicode/internal/prompts"
)

// wordSafe 词内允许的标点(引号内容另论;重定向/替换/展开字符一律不在其中)。
const wordSafePunct = "/-_.:=,%+@^!"

// planSegment 一个管道段:命令名 + 校验后的字面参数。
type planSegment struct {
	name string
	args []string
}

// execPlanBash Plan 模式 bash 入口:共用参数校验 → 解整条命令 → 逐段白名单 → 受控执行。
func (r *Registry) execPlanBash(ctx context.Context, args json.RawMessage) Result {
	var a bashArgs
	if err := decode("bash", args, &a); err != nil {
		return errorResult(err.Error())
	}
	if strings.TrimSpace(a.Command) == "" {
		return errorResult(prompts.BashEmptyCommand)
	}
	if a.TimeoutMS != nil {
		if *a.TimeoutMS < bashMinTimeoutMS || *a.TimeoutMS > bashMaxTimeoutMS {
			return errorResult(fmt.Sprintf(prompts.BashInvalidTimeout, bashMinTimeoutMS, bashMaxTimeoutMS))
		}
	}
	segs, err := parsePlanCommand(a.Command)
	if err != nil {
		return errorResult(fmt.Sprintf(prompts.BashPlanInvalidCommand, err, prompts.BashPlanSupported))
	}
	timeout := time.Duration(bashDefaultTimeoutMS) * time.Millisecond
	if a.TimeoutMS != nil {
		timeout = time.Duration(*a.TimeoutMS) * time.Millisecond
	}
	return runPlanPipeline(ctx, r.Cwd(), segs, timeout)
}

// CheckPlanCommand 校验整条命令是否全部通过 Plan 受限白名单。
// 供 perm 引擎在 plan 档对 bash 做终局判定;语义与受限执行完全一致。
func CheckPlanCommand(cmd string) error {
	_, err := parsePlanCommand(cmd)
	return err
}

// ExecutePlanBash 执行受限 bash(perm 判定放行后的 plan 档专用)。
func (r *Registry) ExecutePlanBash(ctx context.Context, args json.RawMessage) Result {
	return r.execPlanBash(ctx, args)
}

// SplitPipeline 暴露受限 bash 词法切分:按管道拆子命令、引号字面串切词。
// 语法不安全(重定向/替换/展开/;、&、||等)返回错误,调用方退化为整串匹配。
func SplitPipeline(cmd string) ([][]string, error) {
	return tokenizePlan(cmd)
}

// parsePlanCommand 词法切分 + 逐段白名单;全部通过才返回可执行段。
func parsePlanCommand(cmd string) ([]planSegment, error) {
	wordsPerSeg, err := tokenizePlan(cmd)
	if err != nil {
		return nil, err
	}
	out := make([]planSegment, 0, len(wordsPerSeg))
	for _, words := range wordsPerSeg {
		seg, err := checkPlanSegment(words)
		if err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, nil
}

// tokenizePlan 把命令串切成「管道段 → 字面词」。
// 支持:空白分词、单/双引号字面串、顶层单个 |。其余语法在词内字符检查中拒绝。
func tokenizePlan(cmd string) ([][]string, error) {
	var segs [][]string
	var words []string
	i, n := 0, len(cmd)
	for i < n {
		c := cmd[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '|':
			if i+1 < n && cmd[i+1] == '|' {
				return nil, fmt.Errorf(prompts.BashPlanLogicalOr)
			}
			if len(words) == 0 {
				return nil, fmt.Errorf(prompts.BashPlanEmptyStage)
			}
			segs = append(segs, words)
			words = nil
			i++
		case c == '\'' || c == '"':
			q := c
			i++
			start := i
			for i < n && cmd[i] != q {
				i++
			}
			if i >= n {
				return nil, fmt.Errorf(prompts.BashPlanUnclosedQuote)
			}
			words = append(words, cmd[start:i])
			i++
		default:
			start := i
			for i < n && !isWordBreak(cmd[i]) {
				i++
			}
			w := cmd[start:i]
			if err := checkWordChars(w); err != nil {
				return nil, err
			}
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		if len(segs) > 0 {
			return nil, fmt.Errorf(prompts.BashPlanEmptyStage)
		}
		return nil, fmt.Errorf(prompts.BashPlanEmptyCommand)
	}
	segs = append(segs, words)
	return segs, nil
}

func isWordBreak(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\r', '|', '\'', '"':
		return true
	}
	return false
}

// checkWordChars 词内字符白名单:字母数字、非 ASCII 与安全标点。
// $ ` * ? [ ] { } ( ) < > & ; # ~ \ 等一律拒绝(重定向/替换/展开/通配)。
func checkWordChars(w string) error {
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c >= 0x80 { // 非 ASCII(中文路径等)放行
			continue
		}
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if strings.IndexByte(wordSafePunct, c) >= 0 {
			continue
		}
		return fmt.Errorf(prompts.BashPlanInvalidChar, string(rune(c)), w)
	}
	return nil
}

var (
	reDigits    = regexp.MustCompile(`^[0-9]+$`)
	reCount     = regexp.MustCompile(`^-[0-9]+$`)
	reNCount    = regexp.MustCompile(`^-n[0-9]+$`)
	reCCount    = regexp.MustCompile(`^-c[0-9]+$`)
	reLsFlags   = regexp.MustCompile(`^-[1adFhlRtS]+$`)
	reWcFlags   = regexp.MustCompile(`^-[clwmL]+$`)
	reGitGlobal = regexp.MustCompile(`^-n[0-9]+$|^-[0-9]+$`)
)

// checkPlanSegment 单段白名单:命令 + 参数逐个核对,返回实际执行的 argv。
// git log 强制注入 --no-textconv --no-ext-diff(置于 -- 之前)。
func checkPlanSegment(words []string) (planSegment, error) {
	reject := func(reason string) (planSegment, error) {
		return planSegment{}, fmt.Errorf(prompts.BashPlanRejected, reason)
	}
	name := words[0]
	rest := words[1:]
	switch name {
	case "pwd":
		if len(rest) != 0 {
			return reject(prompts.BashPlanPwdArguments)
		}
		return planSegment{name: "pwd"}, nil
	case "ls":
		for _, w := range rest {
			if strings.HasPrefix(w, "-") && !reLsFlags.MatchString(w) {
				return reject(fmt.Sprintf(prompts.BashPlanLsFlag, w))
			}
		}
		return planSegment{name: "ls", args: rest}, nil
	case "head", "tail":
		if err := checkHeadTail(rest); err != nil {
			return planSegment{}, err
		}
		return planSegment{name: name, args: rest}, nil
	case "wc":
		for _, w := range rest {
			if strings.HasPrefix(w, "-") && !reWcFlags.MatchString(w) {
				return reject(fmt.Sprintf(prompts.BashPlanWcFlag, w))
			}
		}
		return planSegment{name: "wc", args: rest}, nil
	case "git":
		if len(rest) == 0 || rest[0] != "log" {
			return reject(fmt.Sprintf(prompts.BashPlanGitSubcommand, firstOr(rest, "")))
		}
		args, err := checkGitLog(rest[1:])
		if err != nil {
			return planSegment{}, err
		}
		return planSegment{name: "git", args: append([]string{"log", "--no-textconv", "--no-ext-diff"}, args...)}, nil
	}
	return reject(fmt.Sprintf(prompts.BashPlanUnknownCommand, name))
}

func firstOr(xs []string, def string) string {
	if len(xs) > 0 {
		return xs[0]
	}
	return def
}

// checkHeadTail head/tail 参数:数量旗标(-N、-n N、-nN、-c N、-cN)+ 文件操作数。
func checkHeadTail(rest []string) error {
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		switch {
		case reCount.MatchString(w), reNCount.MatchString(w), reCCount.MatchString(w):
		case w == "-n" || w == "-c":
			if i+1 >= len(rest) || !reDigits.MatchString(rest[i+1]) {
				return fmt.Errorf(prompts.BashPlanExpectedCount, w)
			}
			i++
		case strings.HasPrefix(w, "-"):
			return fmt.Errorf(prompts.BashPlanUnknownFlag, w)
		}
	}
	return nil
}

// checkGitLog git log 参数:-N / -n N 与有限长旗标;-- 之后只当路径/版本。
func checkGitLog(rest []string) ([]string, error) {
	allowed := map[string]bool{
		"--oneline": true, "--stat": true, "-p": true, "-u": true,
		"--follow": true, "--all": true, "--no-merges": true,
	}
	for i := 0; i < len(rest); i++ {
		w := rest[i]
		if w == "--" {
			break // 之后全部视为路径/版本,字符检查已过
		}
		if strings.HasPrefix(w, "-") {
			switch {
			case reGitGlobal.MatchString(w):
			case w == "-n":
				if i+1 >= len(rest) || !reDigits.MatchString(rest[i+1]) {
					return nil, fmt.Errorf(prompts.BashPlanExpectedCount, w)
				}
				i++
			case allowed[w]:
			default:
				return nil, fmt.Errorf(prompts.BashPlanGitFlag, w)
			}
		}
	}
	return rest, nil
}

// planEnv 受控环境:最小变量 + 禁分页/禁系统配置/禁终端交互。
func planEnv() []string {
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"TERM=dumb",
		"PAGER=cat", "GIT_PAGER=cat",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	}
	for _, k := range []string{"TZ", "LANG", "LC_ALL"} {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// runPlanPipeline 执行校验后的管道:各段直接 exec 可信可执行文件,
// stdout 串管,stderr 按段合并;结尾标记与普通 bash 工具一致。
func runPlanPipeline(ctx context.Context, dir string, segs []planSegment, timeout time.Duration) Result {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	var stdout bytes.Buffer
	stderrs := make([]bytes.Buffer, len(segs))
	cmds := make([]*exec.Cmd, len(segs))
	for i, seg := range segs {
		path, err := exec.LookPath(seg.name)
		if err != nil {
			return errorResult(fmt.Sprintf(prompts.BashPlanMissingBinary, seg.name))
		}
		cmds[i] = exec.CommandContext(cctx, path, seg.args...)
		cmds[i].Dir = dir
		cmds[i].Env = planEnv()
		cmds[i].WaitDelay = bashWaitDelay
		configureBashCancellation(cmds[i])
		if i == len(segs)-1 {
			cmds[i].Stdout = &stdout
		}
		cmds[i].Stderr = &stderrs[i]
	}
	for i := 1; i < len(cmds); i++ { // 串管:前段 stdout → 后段 stdin
		pr, pw, err := os.Pipe()
		if err != nil {
			return errorResult(fmt.Sprintf(prompts.BashPlanPipeFailed, err))
		}
		cmds[i-1].Stdout = pw
		cmds[i].Stdin = pr
	}
	exit := -1
	for _, cmd := range cmds {
		if err := cmd.Start(); err != nil {
			return errorResult(fmt.Sprintf(prompts.BashPlanStartFailed, err))
		}
	}
	// 立即关闭父进程持有的段间管道句柄:子进程已各自继承,
	// 父端不关,后段永远等不到 EOF
	for i := 1; i < len(cmds); i++ {
		if f, ok := cmds[i-1].Stdout.(*os.File); ok {
			f.Close()
		}
		if f, ok := cmds[i].Stdin.(*os.File); ok {
			f.Close()
		}
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok && exit < 0 {
				exit = exitErr.ExitCode()
			} else if exit < 0 {
				exit = 127
			}
		}
	}

	elapsed := time.Since(start).Milliseconds()
	var sb strings.Builder
	sb.Write(stdout.Bytes())
	for i := range stderrs { // stderr 按段顺序合并
		if stderrs[i].Len() > 0 {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.Write(stderrs[i].Bytes())
		}
	}
	if sb.Len() > 0 {
		sb.WriteByte('\n')
	}
	switch {
	case cctx.Err() == context.DeadlineExceeded:
		sb.WriteString(fmt.Sprintf(prompts.BashTimedOut, elapsed))
	case cctx.Err() == context.Canceled:
		sb.WriteString(fmt.Sprintf(prompts.BashCanceled, elapsed))
	case exit < 0:
		sb.WriteString(fmt.Sprintf(prompts.BashExit, 0))
	default:
		sb.WriteString(fmt.Sprintf(prompts.BashExit, exit))
	}
	interrupted := ctx.Err() != nil
	return Result{Output: Output{Content: truncateResult(sb.String()), Interrupted: interrupted}, IsError: interrupted}
}
