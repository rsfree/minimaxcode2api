package quota

import "context"

// freshKey 是 context 里的「绕过额度缓存」标记。
//
// 面板自动刷新与窗口到点重置需要立刻拿到上游最新快照；默认 60s 缓存会把
// 「窗口刚重置」旧快照的 100% 再展示一分钟。标记走 context 而不是改
// Deps 签名，面板与 server 两边都不用为一次强刷引入新接口。
type freshKey struct{}

// WithFresh 返回带「绕过缓存」标记的 ctx。
func WithFresh(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, freshKey{}, true)
}

// IsFresh 报告 ctx 是否要求绕过缓存。
func IsFresh(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(freshKey{}).(bool)
	return v
}
