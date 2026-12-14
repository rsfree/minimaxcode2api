package pool

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/linguo2625469/minimaxcode2api/internal/config"
	"github.com/linguo2625469/minimaxcode2api/internal/store"
)

func newTestPool(t *testing.T, ids ...string) (*Pool, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.DataDir = dir
	holder := config.NewHolder(cfg)
	st, err := store.Open(filepath.Join(dir, "accounts.json"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, id := range ids {
		if err := st.Add(&store.Account{ID: id, AccessToken: "tok-" + id}); err != nil {
			t.Fatalf("store.Add: %v", err)
		}
	}
	return New(holder, st), cfg
}

// scopeLeft 读该账号在某个计费单元上的剩余 402 冷却时长。
func scopeLeft(p *Pool, id, scope string) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.state[id]
	if !ok {
		return 0
	}
	b := s.billing[scope]
	if b == nil {
		return 0
	}
	return time.Until(b.until)
}

// cooldownLeft 读该账号剩余冷却时长（同包测试可直接看 state）。
func cooldownLeft(p *Pool, id string) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.state[id]
	if !ok {
		return 0
	}
	return time.Until(s.cooldownUntil)
}

// 没有模型上下文的 402 仍按整号冷却（兼容路径）。
func TestBillingFailureCoolsAccountWithoutScope(t *testing.T) {
	p, cfg := newTestPool(t, "a1")
	want := cfg.Pool.CooldownBilling.Std()

	p.Failure("a1", 402, "")
	got := cooldownLeft(p, "a1")
	if got < want-time.Second || got > want+time.Second {
		t.Fatalf("402 冷却 = %v，期望约 %v", got, want)
	}

	// 冷却中的账号不能再被选中。
	if _, err := p.Pick("", nil); err != ErrAllBusy {
		t.Fatalf("冷却中应返回 ErrAllBusy，实际 %v", err)
	}
}

// 402 必须按模型冷却：普号未开放 M4 时，账号的 M3 容量不能一起被冻掉。
func TestBillingScopeDoesNotFreezeOtherModels(t *testing.T) {
	p, _ := newTestPool(t, "a1")

	p.Failure("a1", 402, "minimax-m4")
	if _, err := p.Pick("minimax-m4", nil); err != ErrAllBilling {
		t.Fatalf("M4 应返回 ErrAllBilling（无额度/权限，不是忙），实际 %v", err)
	}
	lease, err := p.Pick("minimax-m3", nil)
	if err != nil {
		t.Fatalf("M3 不该受 M4 的 402 影响: %v", err)
	}
	lease.Release()

	// 该模型成功一次只清自己的冷却。
	p.Success("a1", "minimax-m4")
	lease, err = p.Pick("minimax-m4", nil)
	if err != nil {
		t.Fatalf("成功后 M4 应恢复: %v", err)
	}
	lease.Release()
}

// 全部账号都被同一模型 402 拒过：返回 ErrAllBilling，而不是当成"忙"回 429。
func TestPickAllScopeCooledReturnsBilling(t *testing.T) {
	p, _ := newTestPool(t, "a1", "a2")

	p.Failure("a1", 402, "minimax-m4")
	p.Failure("a2", 402, "minimax-m4")

	if _, err := p.Pick("minimax-m4", nil); err != ErrAllBilling {
		t.Fatalf("M4 应返回 ErrAllBilling，实际 %v", err)
	}
	// 同一批账号跑 M3 仍然可用：402 只冻了 M4。
	lease, err := p.Pick("minimax-m3", nil)
	if err != nil {
		t.Fatalf("M3 不该被 M4 的 402 影响: %v", err)
	}
	lease.Release()
}

// 同一模型的连续 402 指数退避并封顶；一次成功立刻清零该 scope。
func TestBillingScopeBackoffAndReset(t *testing.T) {
	p, cfg := newTestPool(t, "a1")
	base := cfg.Pool.CooldownBilling.Std()
	maxD := cfg.Pool.CooldownBillingMax.Std()
	if maxD < base {
		t.Fatalf("CooldownBillingMax(%v) 小于 CooldownBilling(%v)", maxD, base)
	}

	steps := []time.Duration{base, 2 * base, 4 * base, 8 * base}
	for i, want := range steps {
		p.Failure("a1", 402, "minimax-m4")
		capped := want
		if capped > maxD {
			capped = maxD
		}
		got := scopeLeft(p, "a1", "minimax-m4")
		if got < capped-time.Second || got > capped+time.Second {
			t.Fatalf("第 %d 次 402 冷却 = %v，期望约 %v", i+1, got, capped)
		}
	}

	for i := 0; i < 10; i++ {
		p.Failure("a1", 402, "minimax-m4")
	}
	if got := scopeLeft(p, "a1", "minimax-m4"); got > maxD+time.Second {
		t.Fatalf("冷却超过上限: %v > %v", got, maxD)
	}

	p.Success("a1", "minimax-m4")
	if got := scopeLeft(p, "a1", "minimax-m4"); got > time.Second {
		t.Fatalf("成功后应清该模型冷却，实际还剩 %v", got)
	}
}

// 429 与 402 必须是两条独立的退避阶梯。
// 共用一个 stage 的后果：一次频控 + 一次额度不足就跳到 2 倍，
// 把「刚打满的账号」估成「已经打满两轮」，恢复时间越拖越久。
func TestBillingAndRateLimitStagesIndependent(t *testing.T) {
	p, cfg := newTestPool(t, "a1")

	p.Failure("a1", 429, "")
	p.Failure("a1", 402, "minimax-m4")

	p.mu.Lock()
	s := p.state["a1"]
	stage429, stage402 := s.cooldownStage, s.billingStage
	scopeStage := 0
	if b := s.billing["minimax-m4"]; b != nil {
		scopeStage = b.stage
	}
	p.mu.Unlock()

	if stage429 != 1 || stage402 != 0 || scopeStage != 1 {
		t.Fatalf("阶梯计数 = 429:%d 全局402:%d M4:%d，期望 1/0/1", stage429, stage402, scopeStage)
	}

	// 429 是整号冷却（取 429 的 base）；402 只冷却 M4。
	want := cfg.Pool.Cooldown429.Std()
	if got := cooldownLeft(p, "a1"); got < want-time.Second || got > want+time.Second {
		t.Fatalf("整号冷却 = %v，应为 429 的 %v", got, want)
	}
	if got := scopeLeft(p, "a1", "minimax-m4"); got < cfg.Pool.CooldownBilling.Std()-time.Second {
		t.Fatalf("M4 冷却 = %v，应约 %v", got, cfg.Pool.CooldownBilling.Std())
	}
}

// backoff 的边界：stage=0/1 取 base，超限返回 max，非正 base 返回 0。
func TestBackoffEdges(t *testing.T) {
	base, max := time.Minute, 10*time.Minute
	for _, c := range []struct {
		stage int
		want  time.Duration
	}{
		{0, base}, {1, base}, {2, 2 * base}, {3, 4 * base}, {4, 8 * base}, {5, max}, {99, max},
	} {
		if got := backoff(base, max, c.stage); got != c.want {
			t.Errorf("backoff(stage=%d) = %v，期望 %v", c.stage, got, c.want)
		}
	}
	if got := backoff(0, max, 3); got != 0 {
		t.Errorf("base=0 应返回 0，实际 %v", got)
	}
}

// 额度窗口挂起：SetQuotaReset 设成未来时刻后账号不可选，到点自动恢复
// （不需要任何定时器或显式 Reset），Snapshot 的冷却倒计时也指向该时刻。
func TestQuotaResetAutoRecovers(t *testing.T) {
	p, _ := newTestPool(t, "a1")
	until := time.Now().Add(120 * time.Millisecond)
	p.SetQuotaReset("a1", until)

	if _, err := p.Pick("minimax-m3", nil); err != ErrAllBusy {
		t.Fatalf("挂起中应返回 ErrAllBusy，实际 %v", err)
	}
	if !p.AllCooling("minimax-m3") {
		t.Fatal("挂起中 AllCooling 应为 true")
	}
	st := p.Snapshot()["a1"]
	if st.Available || !st.QuotaUntil.Equal(until) {
		t.Fatalf("快照不对: %+v", st)
	}
	if d := st.CooldownUntil.Sub(until); d < -time.Millisecond || d > time.Millisecond {
		t.Fatalf("CooldownUntil = %v，应等于挂起时刻 %v", st.CooldownUntil, until)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		lease, err := p.Pick("minimax-m3", nil)
		if err == nil {
			lease.Release()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("到点后应自动恢复，实际仍 %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// 解除额度挂起只清 quotaUntil，不能顺带清掉普通冷却/模型 402 冷却；
// 面板「清冷却」Reset 才清全部。
func TestQuotaResetClearDoesNotTouchOtherCooldowns(t *testing.T) {
	p, _ := newTestPool(t, "a1")
	p.Failure("a1", 402, "minimax-m4")
	p.Failure("a1", 500, "")
	p.SetQuotaReset("a1", time.Now().Add(time.Hour))

	// 窗口恢复（非触顶）：只解除额度挂起，402/5xx 冷却保持。
	p.SetQuotaReset("a1", time.Time{})
	if got := scopeLeft(p, "a1", "minimax-m4"); got <= 0 {
		t.Fatal("模型 402 冷却不应被额度恢复清掉")
	}
	if got := cooldownLeft(p, "a1"); got <= 0 {
		t.Fatal("普通冷却不应被额度恢复清掉")
	}

	// 面板 Reset 才全部清空。
	p.SetQuotaReset("a1", time.Now().Add(time.Hour))
	p.Reset("a1")
	st := p.Snapshot()["a1"]
	if !st.Available || !st.QuotaUntil.IsZero() || len(st.Billing) != 0 {
		t.Fatalf("Reset 后应全部清空: %+v", st)
	}
}

// 窗口重置更早到来时，旧的 429/402 退避不能把账号继续压过重置时刻：
// 否则虽然 quotaUntil 到点失效，账号仍被 5m→30m 的冷却挡住，不算自动恢复。
func TestQuotaResetCapsEarlierCooldowns(t *testing.T) {
	p, _ := newTestPool(t, "a1")
	p.Failure("a1", 429, "")
	p.Failure("a1", 402, "minimax-m3")

	until := time.Now().Add(120 * time.Millisecond)
	p.SetQuotaReset("a1", until)

	if got := cooldownLeft(p, "a1"); got > 500*time.Millisecond {
		t.Fatalf("普通冷却未被压到重置时刻: 还剩 %v", got)
	}
	if got := scopeLeft(p, "a1", "minimax-m3"); got > 500*time.Millisecond {
		t.Fatalf("模型冷却未被压到重置时刻: 还剩 %v", got)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		lease, err := p.Pick("minimax-m3", nil)
		if err == nil {
			lease.Release()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("到重置时刻应可再次选号，实际 %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}
