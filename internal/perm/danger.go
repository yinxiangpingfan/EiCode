// danger.go 内置危险命令集(仅 bash):建立在词法切分之上,不是正则黑名单。
// deny 级:无日常合法用途,任何档位/规则/审批记忆不可越过,不弹卡片直接拒。
// confirm 级:危险但常有合法用途,user-once 询问(不提供「始终允许」)。
// 语法不安全(重定向/替换/展开/;、&、||等切分失败)时退化为整串检测。
package perm

import (
	"regexp"
	"strings"

	"eicode/internal/tool"
)

// systemRoots rm/chmod 类递归操作的绝对禁区(首段命中即拒)。
var systemRoots = map[string]bool{
	"usr": true, "etc": true, "var": true, "bin": true, "sbin": true,
	"lib": true, "lib64": true, "boot": true, "dev": true, "home": true,
	"Users": true, "System": true, "Applications": true, "private": true,
	"opt": true, "srv": true, "root": true, "proc": true, "sys": true,
}

// fetchers 远程取流命令;interpreters 可执行流脚本的解释器。
var fetchers = map[string]bool{"curl": true, "wget": true}
var interpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true,
	"python": true, "python3": true, "node": true, "perl": true, "ruby": true,
}

// reForkBomb / reRawDiskWrite 整串兜底(切分失败时使用)。
var (
	reForkBomb    = regexp.MustCompile(`:\(\)\s*\{.*\|.*&.*\}|:\{\:\|:&\}`)
	reRawDisk     = regexp.MustCompile(`>\s*/dev/(sd|disk|nvme|hd)`)
	rePipeToSh    = regexp.MustCompile(`\|\s*(sudo\s+)?(sh|bash|zsh)\b`)
	reFetchStream = regexp.MustCompile(`\b(curl|wget)\b[^|]*\|\s*\b(sh|bash|zsh|python3?|node|perl|ruby)\b`)
)

// dangerDeny 命中 deny 级返回原因文案,否则空串。
func dangerDeny(cmd string) string {
	if reForkBomb.MatchString(cmd) {
		return "fork bomb"
	}
	if reRawDisk.MatchString(cmd) {
		return "raw write to a disk device"
	}
	segs, err := tool.SplitPipeline(cmd)
	if err != nil {
		// 切分失败:整串兜底(管道进解释器 + curl/wget 组合)。
		if reFetchStream.MatchString(cmd) {
			return "piping a remote download into a script interpreter"
		}
		return ""
	}
	// 管道进解释器且存在远程取流段:下载即执行。
	hasFetch := false
	for _, seg := range segs {
		if fetchers[firstWord(seg)] {
			hasFetch = true
			break
		}
	}
	if hasFetch {
		for _, seg := range segs {
			if interpreters[firstWord(seg)] {
				return "piping a remote download into a script interpreter"
			}
		}
	}
	for _, seg := range segs {
		name := firstWord(seg)
		switch {
		case strings.HasPrefix(name, "mkfs"):
			return "filesystem format (" + name + ")"
		case name == "dd":
			for _, a := range seg[1:] {
				if strings.HasPrefix(a, "of=/dev/") {
					return "raw write to a block device (dd of=/dev/…)"
				}
			}
		case name == "rm":
			if why, hit := rmSystemTarget(seg); hit {
				return why
			}
		case name == "chmod":
			if hasRecursiveFlag(seg) && systemAbsOperand(seg) != "" {
				return "recursive chmod on a system path (" + systemAbsOperand(seg) + ")"
			}
		}
	}
	return ""
}

var (
	reSudoPrefix    = regexp.MustCompile(`^sudo(\s|$)`)
	reRmRF          = regexp.MustCompile(`\brm\s+(-[a-zA-Z]*R[a-zA-Z]*f|-[a-zA-Z]*r[a-zA-Z]*f)\b`)
	reGitResetHard  = regexp.MustCompile(`\bgit\s+reset\s+--hard\b`)
	reGitPushForce  = regexp.MustCompile(`\bgit\s+push\s+([^|]*\s)?(--force\b|-f\b|--force-with-lease\b)`)
	reGitCleanF     = regexp.MustCompile(`\bgit\s+clean\s+-[a-zA-Z]*f`)
	reGlobalInstall = regexp.MustCompile(`\b(npm|pnpm|yarn|bun)\s+[^|]*\s(-g\b|--global\b|\bglobal\b)`)
)

// dangerConfirm 命中 confirm 级返回原因文案,否则空串。
func dangerConfirm(cmd string) string {
	segs, err := tool.SplitPipeline(cmd)
	if err != nil {
		// 切分失败(含 ~ 等安全字符之外的字面量)时的整串保守识别。
		switch {
		case reSudoPrefix.MatchString(cmd):
			return "sudo (privilege escalation)"
		case reGitResetHard.MatchString(cmd):
			return "git reset --hard"
		case reGitPushForce.MatchString(cmd):
			return "git push --force"
		case reGitCleanF.MatchString(cmd):
			return "git clean -f…"
		case reGlobalInstall.MatchString(cmd):
			return "package manager global install"
		case reRmRF.MatchString(cmd):
			return "rm with recursive force"
		}
		return ""
	}
	for _, seg := range segs {
		name := firstWord(seg)
		rest := seg[1:]
		switch {
		case name == "sudo":
			return "sudo (privilege escalation)"
		case name == "rm":
			if recursiveForce(seg) && systemAbsHit(seg) == "" {
				return "rm with recursive force (" + firstOperand(seg) + ")"
			}
		case name == "git" && len(rest) >= 1:
			switch rest[0] {
			case "push":
				for _, a := range rest[1:] {
					if a == "--force" || a == "-f" || a == "--force-with-lease" {
						return "git push --force"
					}
				}
			case "reset":
				for _, a := range rest[1:] {
					if a == "--hard" {
						return "git reset --hard"
					}
				}
			case "clean":
				for _, a := range rest[1:] {
					if a == "-f" || a == "-fd" || a == "-fdx" || a == "-df" || a == "-dfx" {
						return "git clean -f…"
					}
				}
			}
		case name == "npm" || name == "pnpm" || name == "yarn" || name == "bun":
			for _, a := range rest {
				if a == "-g" || a == "--global" || a == "global" || a == "--global=true" {
					return name + " global install"
				}
			}
		}
	}
	return ""
}

// ---- 段内辅助 ----

func firstWord(seg []string) string {
	if len(seg) == 0 {
		return ""
	}
	return seg[0]
}

func firstOperand(seg []string) string {
	for _, a := range seg[1:] {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// recursiveForce rm 同时带递归与强制旗标(-r/-R 与 -f 任意组合形态)。
func recursiveForce(seg []string) bool {
	r, f := false, false
	for _, a := range seg[1:] {
		if !strings.HasPrefix(a, "-") {
			break
		}
		for _, c := range strings.TrimPrefix(a, "-") {
			switch c {
			case 'r', 'R':
				r = true
			case 'f':
				f = true
			}
		}
	}
	return r && f
}

func hasRecursiveFlag(seg []string) bool {
	for _, a := range seg[1:] {
		if strings.HasPrefix(a, "-") && strings.ContainsAny(a, "rR") {
			return true
		}
	}
	return false
}

// systemAbsOperand 返回第一个系统绝对路径操作数(空串=无)。
func systemAbsOperand(seg []string) string {
	op := systemAbsHit(seg)
	if op == "" {
		return ""
	}
	return op
}

// systemAbsHit 命中系统绝对路径目标则返回该路径(空串=未命中)。
func systemAbsHit(seg []string) string {
	for _, a := range seg[1:] {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if a == "/" || a == "/*" {
			return "/"
		}
		if strings.HasPrefix(a, "/") {
			seg1 := strings.TrimPrefix(a, "/")
			if i := strings.IndexByte(seg1, '/'); i > 0 {
				seg1 = seg1[:i]
			}
			if systemRoots[seg1] {
				return a
			}
		}
		if a == "~" || strings.HasPrefix(a, "~/") || a == "$HOME" {
			return a
		}
	}
	return ""
}

// rmSystemTarget rm 的系统目标:返回 (原因, 是否命中)。
func rmSystemTarget(seg []string) (string, bool) {
	if !recursiveForce(seg) {
		return "", false
	}
	if op := systemAbsHit(seg); op != "" {
		return "rm -rf on a system path (" + op + ")", true
	}
	return "", false
}
