// Package pool 账号池调度：选号、并发租约、冷却与熔断。
//
// 目标只有一个：单个账号出问题时，请求不要跟着一起死。
// 因此所有失败都要落到"账号（+计费单元）维度"的状态上，而不是"请求维度"重试到天荒地老。
//
// 计费单元（scope）：文本是模型 id，媒体是工具名（视频提交再细到上游型号）。
// 402 必须按 scope 冷却 —— 普号未开放 M4 不代表它不能跑 M3。
package pool

import (
	"errors"
	"math/rand"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/config"
	"github.com/linguo2625469/minimaxcode2api/internal/store"
)

var (
	// ErrNoAccount 池里没有可用账号。
	ErrNoAccount = errors.New("没有可用账号")
	// ErrAllBusy 账号都处于冷却或在途上限。
	ErrAllBusy = errors.New("账号全部冷却或在途已满")
	// ErrAllBilling 所有账号在该计费单元上都被 402 拒过（无额度/无权限）。
	// 与 ErrAllBusy 区分：让客户端退避重试没有意义，应如实回 402。
	ErrAllBilling = errors.New("所有账号在该模型上均无额度或权限")
)

type state struct {
	inflight      int
	cooldownUntil time.Time
	// quotaUntil 是「额度窗口耗尽」的自动恢复时间：5h/周窗口在 end_ms 触顶后，
	// 上游不会再放行，直到窗口到点重置。与 cooldownUntil 分开存，是为了
	// 只在窗口重置/额度恢复时解除它，不被一次成功或普通冷却清理误清。
	quotaUntil time.Time
	failures   int
	// cooldownStage 429 指数退避的阶梯计数，成功一次清零。
	cooldownStage int
	// billingStage 无模型上下文的 402 阶梯计数（兼容路径）。
	billingStage int
	// billing 按**计费单元**记录的 402 冷却：键是模型（文本）或工具（媒体）。
	//
	// 为什么不能整号冷却：402 常常是"这个账号没有该模型的权限"（普号未开放 M4），
	// 账号对其他模型完全健康。整号冷却会把 M3 的容量一起误伤。
	billing  map[string]*billingState
	lastPick time.Time
}

// billingState 单个计费单元的 402 冷却与退避阶梯。
type billingState struct {
	until time.Time
	stage int
}

// Pool 账号池。
type Pool struct {
	cfg   *config.Holder
	store *store.Store

	mu    sync.Mutex
	state map[string]*state
	rr    int
	rnd   *rand.Rand
}

func New(cfg *config.Holder, st *store.Store) *Pool {
	return &Pool{
		cfg:   cfg,
		store: st,
		state: map[string]*state{},
		rnd:   rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

func (p *Pool) st(id string) *state {
	s, ok := p.state[id]
	if !ok {
		s = &state{}
		p.state[id] = s
	}
	return s
}

// Lease 一次选号结果，使用完必须 Release。
type Lease struct {
	Account store.Account
	pool    *Pool
	once    sync.Once
}

// Release 归还租约。
func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.pool.mu.Lock()
		defer l.pool.mu.Unlock()
		if s, ok := l.pool.state[l.Account.ID]; ok && s.inflight > 0 {
			s.inflight--
		}
	})
}

// Success 记账成功：清失败计数与冷却。
// scope 非空时只清该计费单元的 402 冷却（一次成功证明这个模型的权限/额度是通的）。
func (p *Pool) Success(id, scope string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.state[id]; ok {
		s.failures = 0
		s.cooldownStage = 0
		s.billingStage = 0
		s.cooldownUntil = time.Time{}
		if scope != "" {
			delete(s.billing, scope)
		}
	}
}

// SetQuotaReset 设置/解除账号的「额度窗口挂起」。
//
// until 在未来：账号挂起到该时刻（通常是上游窗口的 end_time），到点自动失效，
// 不需要定时器——Pick / AllCooling 判断时间即可，等同于"窗口重置后自动恢复"。
// until 为零值或已过去：解除挂起（不影响其他冷却）。
//
// 与 Failure(429/402) 的退避冷却互补：退避只是"别频繁重撞"，这里才是
// "知道确切的恢复时刻，到点自动放行"。
func (p *Pool) SetQuotaReset(id string, until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !until.After(now) {
		if s, ok := p.state[id]; ok {
			s.quotaUntil = time.Time{}
		}
		return
	}
	s := p.st(id)
	s.quotaUntil = until
	// 窗口重置是权威的「可以再试」时刻：之前 429 退避或按模型 402 冷却
	// 不能比它活得更久，否则窗口都重置了账号还被旧冷却压着。
	if s.cooldownUntil.After(until) {
		s.cooldownUntil = until
	}
	for _, b := range s.billing {
		if b != nil && b.until.After(until) {
			b.until = until
		}
	}
}

// Cooldown 直接把账号打入冷却（例如 429）。
func (p *Pool) Cooldown(id string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.st(id)
	if d <= 0 {
		return
	}
	until := time.Now().Add(d)
	if until.After(s.cooldownUntil) {
		s.cooldownUntil = until
	}
}

// Failure 记一次失败并按配置施加冷却；达到阈值触发熔断。
//
// scope 是计费单元（文本=模型 id，媒体=工具名）。402 只冷却该 scope：
// 普号可能只是没有某个模型，账号对其他模型的容量不能一起冻掉。
// scope 为空时退回整号冷却（兼容无模型上下文的调用方）。
func (p *Pool) Failure(id string, status int, scope string) {
	cfg := p.cfg.Load().Pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if status == http.StatusUnavailableForLegalReasons {
		// 审核/法务拦截（451）是内容层错误：既不代表账号坏了，也不该累计到
		// 熔断里。计入的话，一条敏感 prompt 连续三次就能把账号打冷五分钟，
		// 表现为"负缓存"——后续正常请求也被这段窗口挡住。
		return
	}
	s := p.st(id)
	s.failures++

	switch {
	case status == 429:
		s.cooldownStage++
		p.extendLocked(s, backoff(cfg.Cooldown429.Std(), cfg.Cooldown429Max.Std(), s.cooldownStage))

	case status == 402:
		if scope == "" {
			// 兼容路径：没有模型上下文时只能整号冷却。
			s.billingStage++
			p.extendLocked(s, backoff(cfg.CooldownBilling.Std(), cfg.CooldownBillingMax.Std(), s.billingStage))
			return
		}
		if s.billing == nil {
			s.billing = map[string]*billingState{}
		}
		b := s.billing[scope]
		if b == nil {
			b = &billingState{}
			s.billing[scope] = b
		}
		b.stage++
		until := time.Now().Add(backoff(cfg.CooldownBilling.Std(), cfg.CooldownBillingMax.Std(), b.stage))
		if until.After(b.until) {
			b.until = until
		}

	case status == 401 || status == 403:
		// token 失效：短冷却，等刷新或人工处理。
		p.extendLocked(s, cfg.Cooldown5xx.Std()*2)

	case status >= 500:
		p.extendLocked(s, cfg.Cooldown5xx.Std())

	default:
		// 请求本身有问题（400 等），不算账号故障，但连续多次仍然保护一下。
		if s.failures >= cfg.BreakerFailures {
			p.extendLocked(s, cfg.BreakerCooldown.Std())
			s.failures = 0
		}
	}
}

// backoff 返回第 stage 次连续失败应冷却的时长：base × 2^(stage-1)，上限 max。
// stage ≤ 1 时即 base。
func backoff(base, max time.Duration, stage int) time.Duration {
	if base <= 0 {
		return 0
	}
	d := base
	for i := 1; i < stage; i++ {
		if d >= max {
			return max
		}
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

func (p *Pool) extendLocked(s *state, d time.Duration) {
	if d <= 0 {
		return
	}
	until := time.Now().Add(d)
	if until.After(s.cooldownUntil) {
		s.cooldownUntil = until
	}
}

// Pick 选一个账号；exclude 用于同一次请求内的重试换号。
// scope 非空时，跳过该计费单元处于 402 冷却的账号（其他模型仍然可用）。
func (p *Pool) Pick(scope string, exclude map[string]bool) (*Lease, error) {
	cfg := p.cfg.Load()
	now := time.Now()

	accounts := p.store.List()
	if len(accounts) == 0 {
		return nil, ErrNoAccount
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	type cand struct {
		acct     store.Account
		inflight int
		last     time.Time
	}
	var cands []cand
	cooling := 0
	scopeCooling := 0
	busy := 0
	for _, a := range accounts {
		if a.Disabled || exclude[a.ID] {
			continue
		}
		s := p.st(a.ID)
		if now.Before(s.cooldownUntil) || now.Before(s.quotaUntil) {
			cooling++
			continue
		}
		if s.coolingFor(scope, now) {
			scopeCooling++
			continue
		}
		if s.inflight >= cfg.Pool.MaxInFlightAcct {
			busy++
			continue
		}
		cands = append(cands, cand{acct: a, inflight: s.inflight, last: s.lastPick})
	}
	if len(cands) == 0 {
		switch {
		case busy > 0:
			// 还有账号只是忙，等槽位比直接报错更合理。
			return nil, ErrAllBusy
		case cooling > 0:
			return nil, ErrAllBusy
		case scopeCooling > 0:
			// 全部账号都被这个模型 402 拒过：不是容量问题，重试也没用。
			return nil, ErrAllBilling
		default:
			return nil, ErrNoAccount
		}
	}

	// 总并发闸门：所有账号在途数之和。
	total := 0
	for _, s := range p.state {
		total += s.inflight
	}
	if total >= cfg.Pool.MaxInFlight {
		return nil, ErrAllBusy
	}

	var chosen cand
	switch cfg.Pool.Strategy {
	case "round_robin":
		p.rr = (p.rr + 1) % len(cands)
		chosen = cands[p.rr]
	default:
		// weighted：在途少 + 最久未被选中的优先，取 top-3 后随机，
		// 避免所有请求在同一瞬间挤向同一个"最闲"账号。
		sort.SliceStable(cands, func(i, j int) bool {
			if cands[i].inflight != cands[j].inflight {
				return cands[i].inflight < cands[j].inflight
			}
			return cands[i].last.Before(cands[j].last)
		})
		top := cands
		if len(top) > 3 {
			top = top[:3]
		}
		chosen = top[p.rnd.Intn(len(top))]
	}

	s := p.st(chosen.acct.ID)
	s.inflight++
	s.lastPick = now
	return &Lease{Account: chosen.acct, pool: p}, nil
}

// Stats 面板展示用的账号状态。
type Stats struct {
	ID            string    `json:"id"`
	Inflight      int       `json:"inflight"`
	CooldownUntil time.Time `json:"cooldown_until"`
	Failures      int       `json:"failures"`
	Available     bool      `json:"available"`
	// QuotaUntil 额度窗口耗尽后的自动恢复时刻（未耗尽时为零值）。
	QuotaUntil time.Time `json:"quota_until,omitempty"`
	// Billing 该账号当前按模型/工具维度的 402 冷却（到期时间）。
	Billing map[string]time.Time `json:"billing,omitempty"`
}

// Snapshot 返回每个账号的运行时状态。
func (p *Pool) Snapshot() map[string]Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	out := make(map[string]Stats, len(p.state))
	for id, s := range p.state {
		var billing map[string]time.Time
		for scope, b := range s.billing {
			if b != nil && now.Before(b.until) {
				if billing == nil {
					billing = map[string]time.Time{}
				}
				billing[scope] = b.until
			}
		}
		until := s.cooldownUntil
		if s.quotaUntil.After(until) {
			until = s.quotaUntil
		}
		out[id] = Stats{
			ID:            id,
			Inflight:      s.inflight,
			CooldownUntil: until,
			Failures:      s.failures,
			Available:     !now.Before(until),
			QuotaUntil:    s.quotaUntil,
			Billing:       billing,
		}
	}
	return out
}

// AllCooling 报告「没有任何能服务该计费单元的账号」。
//
// 用途是给上层的排队逻辑一个刹车：池满分两种——「有人只是忙」等一会儿槽位
// 就会释放，值得排队；「全在冷却」是账号级故障（429/402/5xx），排队只是把
// 客户端拖到超时，应当立刻回 429 让它自己退避。
//
// scope 非空时把"该模型的 402 冷却"也算进去：普号没有 M4 时，M4 请求
// 不该因为别的模型还有容量就去排队。返回 false 也可能是池里一个账号都没有
// （那是 ErrNoAccount 的范畴），交给 Pick 区分。
func (p *Pool) AllCooling(scope string) bool {
	accounts := p.store.List()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, a := range accounts {
		if a.Disabled {
			continue
		}
		s := p.st(a.ID)
		if !now.Before(s.cooldownUntil) && !now.Before(s.quotaUntil) && !s.coolingFor(scope, now) {
			return false
		}
	}
	return len(accounts) > 0
}

// Reset 清除某账号的冷却（面板"恢复"按钮）。
func (p *Pool) Reset(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.state[id]; ok {
		s.cooldownUntil = time.Time{}
		s.quotaUntil = time.Time{}
		s.failures = 0
		s.cooldownStage = 0
		s.billing = nil
	}
}

// coolingFor 报告该账号是否在指定计费单元上处于 402 冷却。
func (s *state) coolingFor(scope string, now time.Time) bool {
	if s == nil || scope == "" {
		return false
	}
	b := s.billing[scope]
	return b != nil && now.Before(b.until)
}
