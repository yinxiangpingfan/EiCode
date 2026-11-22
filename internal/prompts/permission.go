package prompts

import "fmt"

// Permission texts fed back to the model as tool results. Chinese UI copy for
// approval cards lives in the TUI layer; these stay English (model-facing),
// consistent with feedback.go.
const (
	PermDangerDeniedT = "blocked by the built-in dangerous-command guard: %s. " +
		"This class of command is denied outright — it cannot be approved, and no rule or saved approval overrides it. Use a safer alternative."
	PermDangerConfirmT = "high-risk command pending the user's one-time approval: %s. " +
		"The user decides this single execution; it cannot be remembered as always-allowed. Do not retry automatically."
	PermSandboxOutsideT = "%s is outside the workspace sandbox (allowed roots: %s). " +
		"Work within the project directory, or ask the user to add the target directory to sandbox.extra_roots in .eicode/permissions.local.yaml."
	PermRuleDeniedT = "denied by the %s-level permission rule (pattern %q). " +
		"Ask the user to adjust .eicode/permissions.yaml or permissions.local.yaml if this should be allowed."
	PermRuleAskT    = "requires user approval per the %s-level permission rule (pattern %q)."
	PermModeAskT    = "permission mode %q requires user approval before running %s."
	PermRejectedT   = "the user rejected this action. Choose a different approach or ask how to proceed."
	PermRejectedMsg = "the user rejected this action with feedback: %s"
	PermCanceledT   = "the request was canceled before the approval was answered."
)

func PermDangerDenied(why string) string  { return fmt.Sprintf(PermDangerDeniedT, why) }
func PermDangerConfirm(why string) string { return fmt.Sprintf(PermDangerConfirmT, why) }
func PermSandboxOutside(path, roots string) string {
	return fmt.Sprintf(PermSandboxOutsideT, path, roots)
}
func PermRuleDenied(layer, pattern string) string {
	return fmt.Sprintf(PermRuleDeniedT, layer, pattern)
}
func PermRuleAsk(layer, pattern string) string {
	return fmt.Sprintf(PermRuleAskT, layer, pattern)
}
func PermModeAsk(mode, toolName string) string {
	return fmt.Sprintf(PermModeAskT, mode, toolName)
}

// PermRejected 用户拒绝的回灌文案(带可选反馈)。
func PermRejected(feedback string) string {
	if feedback == "" {
		return PermRejectedT
	}
	return fmt.Sprintf(PermRejectedMsg, feedback)
}
