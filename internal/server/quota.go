package server

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/quota"
	"github.com/linguo2625469/minimaxcode2api/internal/store"
)

const (
	// 面板每次进概览都会问一次额度，不缓存会把上游打成筛子。
	quotaTTLSuccess = 60 * time.Second
	// 失败也缓存：上游抖动 + 面板自动刷新 = 请求风暴，这个坑很容易踩。
	quotaTTLFailure = 30 * time.Second
	// 额度是旁路信息，绝不能拖慢概览：单次最多等 8 秒。
	quotaTimeout = 8 * time.Second
)

type quotaEntry struct {
	at   time.Time
	data *quota.ImageFree
	err  error
}

// ImageQuotaForAccount 取某账号的图片生成免费额度。
//
// 走 ensureFresh 取 token —— 与主链路共用同一把**账号级**锁，所以不会出现
// 「面板刷新额度」和「正在跑的请求」同时轮换 refresh_token 把彼此刷成
// invalid_grant。这一点比额度本身更重要。
func (s *Server) ImageQuotaForAccount(ctx context.Context, acct store.Account) (*quota.ImageFree, error) {
	if s.Quota == nil {
		return nil, errors.New("额度客户端未初始化")
	}
	if !quota.IsFresh(ctx) {
		if data, err, ok := s.quotaCached(acct.ID); ok {
			return data, err
		}
	}
	data, err := s.fetchQuota(ctx, acct)
	s.quotaStore(acct.ID, data, err)
	return data, err
}

func (s *Server) quotaCached(id string) (*quota.ImageFree, error, bool) {
	s.quotaMu.Lock()
	defer s.quotaMu.Unlock()
	e, ok := s.quotaCache[id]
	if !ok {
		return nil, nil, false
	}
	ttl := quotaTTLSuccess
	if e.err != nil {
		ttl = quotaTTLFailure
	}
	if time.Since(e.at) >= ttl {
		return nil, nil, false
	}
	return e.data, e.err, true
}

func (s *Server) quotaStore(id string, data *quota.ImageFree, err error) {
	s.quotaMu.Lock()
	defer s.quotaMu.Unlock()
	if s.quotaCache == nil {
		s.quotaCache = map[string]quotaEntry{}
	}
	s.quotaCache[id] = quotaEntry{at: time.Now(), data: data, err: err}
}

func (s *Server) fetchQuota(ctx context.Context, acct store.Account) (*quota.ImageFree, error) {
	fresh, err := s.ensureFresh(ctx, acct, false)
	if err != nil {
		return nil, err
	}
	origin := quota.Origin(s.Cfg.Load().Upstream.BaseURL)
	qctx, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	return s.Quota.ImageFree(qctx, origin, fresh.AccessToken)
}

// ---------- 套餐 / 积分 / 窗口 ----------

const (
	// 套餐与积分变化很慢（只随扣费或签到变动），缓存可以比图片额度更长；
	// 但也不能太长 —— 用户点面板就是为了确认"刚才那次调用扣了多少"。
	planTTLSuccess = 60 * time.Second
	planTTLFailure = 30 * time.Second
	// 两个端点各自最多等 6 秒，且**并发**取：串行会让首屏等 12 秒。
	planTimeout = 6 * time.Second
)

type planEntry struct {
	at   time.Time
	data *quota.Plan
}

func (s *Server) planCached(id string) (*quota.Plan, bool) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	e, ok := s.planCache[id]
	if !ok {
		return nil, false
	}
	ttl := planTTLSuccess
	if e.data == nil || (e.data.Membership == nil && e.data.Window == nil) {
		ttl = planTTLFailure
	}
	now := time.Now()
	if now.Sub(e.at) >= ttl {
		return nil, false
	}
	// 窗口已到重置时间：旧快照里的已用百分比/重置倒计时已经过期，直接穿透。
	if e.data != nil && e.data.Window != nil && windowResetPassed(e.at, e.data.Window, now) {
		return nil, false
	}
	return e.data, true
}

// windowResetPassed 报告快照 e 取回之后，是否有窗口跨过了重置点。
// 只有「取快照时还在未来、现在已经到点」的 end_ms 才算；上游返回过去的
// 时间戳（异常数据）不会让缓存变成永不命中的空转。
func windowResetPassed(fetchedAt time.Time, w *quota.Window, now time.Time) bool {
	ft := fetchedAt.UnixMilli()
	for _, end := range []int64{w.IntervalEndMs, w.WeeklyEndMs} {
		if end > ft && now.UnixMilli() >= end {
			return true
		}
	}
	return false
}

func (s *Server) planStore(id string, data *quota.Plan) {
	s.planMu.Lock()
	defer s.planMu.Unlock()
	if s.planCache == nil {
		s.planCache = map[string]planEntry{}
	}
	s.planCache[id] = planEntry{at: time.Now(), data: data}
}

// PlanForAccount 取某账号的「套餐 / 积分 / 窗口」快照。
//
// 两个上游端点并发取，任何一个失败只标记它自己那一段 —— 面板绝不能因为
// 窗口接口抖动就连积分都不显示。只有「拿不到 token」才整体返回 error。
//
// 与 ImageQuotaForAccount 一样走 ensureFresh：共用账号级锁，避免面板刷新
// 与主链路竞态把 refresh_token 刷成 invalid_grant。
func (s *Server) PlanForAccount(ctx context.Context, acct store.Account) (*quota.Plan, error) {
	if s.Quota == nil {
		return nil, errors.New("额度客户端未初始化")
	}
	if !quota.IsFresh(ctx) {
		if data, ok := s.planCached(acct.ID); ok {
			return data, nil
		}
	}
	fresh, err := s.ensureFresh(ctx, acct, false)
	if err != nil {
		return nil, err
	}
	origin := quota.Origin(s.Cfg.Load().Upstream.BaseURL)
	planOrigin := quota.PlanOrigin(origin)
	token := fresh.AccessToken

	out := &quota.Plan{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		mctx, cancel := context.WithTimeout(ctx, planTimeout)
		defer cancel()
		m, err := s.Quota.Membership(mctx, origin, token)
		if err != nil {
			out.MembershipError = err.Error()
			return
		}
		out.Membership = m
	}()
	go func() {
		defer wg.Done()
		wctx, cancel := context.WithTimeout(ctx, planTimeout)
		defer cancel()
		w, err := s.Quota.WindowUsage(wctx, planOrigin, token)
		if err != nil {
			out.WindowError = err.Error()
			return
		}
		out.Window = w
	}()
	wg.Wait()

	s.planStore(acct.ID, out)
	// 顺手把窗口状态同步到账号池：面板一打开就能让「窗口已耗尽」的账号
	// 挂到准确的重置时刻，也顺带在窗口重置后立刻解除挂起。
	s.applyWindowReset(acct.ID, out.Window, time.Now())
	return out, nil
}

// ---------- 窗口重置 → 账号池自动恢复 ----------

const (
	// 窗口 end_time 是上游给出的「重置时刻」，本地时钟/上游落库可能有秒级偏差，
	// 多等几秒再放行，避免刚好卡在边界上再吃一次 429。
	quotaResetGrace = 5 * time.Second
	// 上游时间戳异常（比如毫秒/秒混用）时宁可忽略，别把账号挂到几年后。
	quotaResetMaxHorizon = 8 * 24 * time.Hour
	// 每个账号两次窗口同步的最小间隔：429/402 风暴下额度接口不能被反复打。
	quotaSyncInterval = 15 * time.Second
	// 窗口查询是旁路：最多等 8 秒，与面板额度超时同量级。
	quotaSyncTimeout = 8 * time.Second
)

// applyWindowReset 把一次窗口快照翻译成账号池的挂起/恢复。
//
//   - 任一窗口已用 >= 100% 且重置时间在未来 → 挂到「最晚的触顶窗口」重置时刻；
//   - 窗口都未触顶 → 解除额度挂起（不碰普通冷却/模型维度 402 冷却）；
//   - w 为 nil（免费号/窗口不可用）→ 不动，避免拿不到数据时误解除。
func (s *Server) applyWindowReset(id string, w *quota.Window, now time.Time) {
	if s.Pool == nil || w == nil {
		return
	}
	until, ok := w.ExhaustedUntil(now)
	if !ok {
		s.Pool.SetQuotaReset(id, time.Time{})
		return
	}
	until = until.Add(quotaResetGrace)
	if until.Sub(now) > quotaResetMaxHorizon {
		log.Printf("额度自动重置：账号 %s 的重置时间 %s 超出合理范围，忽略", id, until.Format(time.RFC3339))
		return
	}
	s.Pool.SetQuotaReset(id, until)
	log.Printf("额度自动重置：账号 %s 窗口触顶（5h %s / 周 %s），挂起到 %s 自动恢复",
		id, w.IntervalUsedPercent, w.WeeklyUsedPercent, until.Local().Format("01-02 15:04:05"))
}

// scheduleQuotaSync 在额度类失败后异步查一次窗口用量（去重 + 限频）。
//
// 为什么不在请求路径里同步查：多一次上游往返（最多 6s）会拖慢本就要失败的请求；
// 而池里的退避冷却已经先把账号压住，后台拿到精确重置时间后再把冷却对齐即可。
func (s *Server) scheduleQuotaSync(acct store.Account) {
	if s.Quota == nil {
		return
	}
	s.quotaSyncMu.Lock()
	if s.quotaSyncBusy == nil {
		s.quotaSyncBusy = map[string]bool{}
	}
	if s.quotaSyncAt == nil {
		s.quotaSyncAt = map[string]time.Time{}
	}
	if s.quotaSyncBusy[acct.ID] || time.Since(s.quotaSyncAt[acct.ID]) < quotaSyncInterval {
		s.quotaSyncMu.Unlock()
		return
	}
	s.quotaSyncBusy[acct.ID] = true
	s.quotaSyncAt[acct.ID] = time.Now()
	s.quotaSyncMu.Unlock()

	go func() {
		defer func() {
			s.quotaSyncMu.Lock()
			delete(s.quotaSyncBusy, acct.ID)
			s.quotaSyncMu.Unlock()
		}()
		s.syncQuotaWindow(acct)
	}()
}

// syncQuotaWindow 查一次该账号的 5h/周窗口，并把结果应用到账号池。
// 走 ensureFresh 共用账号级锁，避免和主链路/面板抢同一个 refresh_token。
func (s *Server) syncQuotaWindow(acct store.Account) {
	ctx, cancel := context.WithTimeout(context.Background(), quotaSyncTimeout)
	defer cancel()
	fresh, err := s.ensureFresh(ctx, acct, false)
	if err != nil {
		return
	}
	origin := quota.Origin(s.Cfg.Load().Upstream.BaseURL)
	planOrigin := quota.PlanOrigin(origin)
	w, err := s.Quota.WindowUsage(ctx, planOrigin, fresh.AccessToken)
	if err != nil || w == nil {
		return
	}
	s.applyWindowReset(acct.ID, w, time.Now())
}
