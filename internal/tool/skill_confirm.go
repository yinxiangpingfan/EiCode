package tool

import "context"

type skillConfirmKey struct{}

// WithSkillConfirm gives trusted Go tool implementations the turn's one-time confirmation path.
func WithSkillConfirm(ctx context.Context, confirm func(context.Context, string, string) bool) context.Context {
	return context.WithValue(ctx, skillConfirmKey{}, confirm)
}

func confirmSkill(ctx context.Context, summary, reason string) bool {
	confirm, _ := ctx.Value(skillConfirmKey{}).(func(context.Context, string, string) bool)
	return confirm != nil && ctx.Err() == nil && confirm(ctx, summary, reason) && ctx.Err() == nil
}
