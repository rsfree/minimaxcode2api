/* MiniMax Code 2 API 管理台前端
   无框架、无构建步骤；所有文本走 textContent，避免把上游错误信息当 HTML 注入。 */
(() => {
  'use strict';

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

  const KEY_STORE = 'mmx2a.key';

  const state = {
    key: localStorage.getItem(KEY_STORE) || '',
    view: 'overview',
    accounts: [],
    tasks: [],
    api: null,
    apiSelected: '',
    voices: null,
    voiceSelected: null,
    voiceURL: '',
    pollTimer: null,
    logTimer: null,
    quotaTimer: null,
    quotaLastLoad: 0,
    quotaResetFired: new Set(),
    busy: false,
  };

  // ---------- 基础工具 ----------

  const fmtNum = (n) => {
    n = Number(n) || 0;
    if (n >= 1e8) return (n / 1e8).toFixed(2) + ' 亿';
    if (n >= 1e4) return (n / 1e4).toFixed(n >= 1e6 ? 0 : 1) + ' 万';
    return String(n);
  };

  const fmtDuration = (ms) => {
    ms = Number(ms) || 0;
    if (ms < 1000) return ms + 'ms';
    if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
    return (ms / 60000).toFixed(1) + 'min';
  };

  const fmtClock = (iso) => {
    if (!iso) return '—';
    const d = new Date(iso);
    if (isNaN(d)) return '—';
    const p = (x) => String(x).padStart(2, '0');
    return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
  };

  const fmtLeft = (sec) => {
    sec = Number(sec) || 0;
    if (sec <= 0) return '已过期';
    if (sec < 60) return Math.ceil(sec) + ' 秒';
    if (sec < 3600) return Math.round(sec / 60) + ' 分钟';
    if (sec < 86400) return (sec / 3600).toFixed(1) + ' 小时';
    return (sec / 86400).toFixed(1) + ' 天';
  };

  const el = (tag, cls, text) => {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    return n;
  };

  let toastTimer = null;
  const toast = (msg, isErr = false) => {
    const t = $('#toast');
    // 🔴 hidden 必须显式去掉：CSS 里有 [hidden]{display:none!important}，
    // 只改 className 的话提示永远是隐藏的 —— 之前面板所有操作都"没有反馈"，
    // 根因就在这里（toast 元素带 hidden 属性，JS 从没移除过）。
    t.hidden = false;
    t.textContent = msg;
    t.className = 'toast show' + (isErr ? ' err' : '');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { t.className = 'toast'; }, 3200);
  };

  // ---------- API ----------

  async function api(path, opts = {}) {
    const headers = Object.assign({ 'Content-Type': 'application/json' }, opts.headers || {});
    if (state.key) headers.Authorization = 'Bearer ' + state.key;
    const res = await fetch(path, Object.assign({}, opts, { headers }));
    const text = await res.text();
    let data = null;
    if (text) {
      try { data = JSON.parse(text); } catch { data = { raw: text }; }
    }
    if (!res.ok) {
      const msg = (data && data.error && (data.error.message || data.error.code)) || text || ('HTTP ' + res.status);
      const err = new Error(typeof msg === 'string' ? msg : JSON.stringify(msg));
      err.status = res.status;
      throw err;
    }
    return data;
  }

  // ---------- 登录 ----------

  function showGate() {
    $('#gate').hidden = false;
    $('#shell').hidden = true;
    setTimeout(() => { const k = $('#gate-key'); if (k) k.focus(); }, 50);
  }

  function showShell() {
    $('#gate').hidden = true;
    $('#shell').hidden = false;
    navigate(location.hash || '#/overview', true);
  }

  async function tryLogin(key) {
    state.key = key;
    await api('/panel/api/login', { method: 'POST', body: JSON.stringify({ key }) });
    localStorage.setItem(KEY_STORE, key);
  }

  $('#gate-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const key = $('#gate-key').value.trim();
    const errBox = $('#gate-err');
    errBox.hidden = true;
    if (!key) return;
    try {
      await tryLogin(key);
      showShell();
    } catch (err) {
      errBox.textContent = err.message || '登录失败';
      errBox.hidden = false;
    }
  });

  $('#logout').addEventListener('click', () => {
    localStorage.removeItem(KEY_STORE);
    state.key = '';
    stopPolling();
    stopLogAuto();
    stopQuotaAuto();
    stopTaskAuto();
    stopTaskSync();
    showGate();
  });

  // ---------- 路由 ----------

  const views = ['overview', 'accounts', 'models', 'api', 'voices', 'tasks', 'signin', 'logs', 'probes', 'settings'];

  function navigate(hash, silent) {
    const name = String(hash || '').replace(/^#\/?/, '') || 'overview';
    const view = views.includes(name) ? name : 'overview';
    state.view = view;
    $$('.view').forEach((v) => v.classList.toggle('active', v.id === 'view-' + view));
    $$('#nav a').forEach((a) => a.classList.toggle('active', a.dataset.view === view));
    if (!silent) location.hash = '#/' + view;
    loadView(view);
  }

  window.addEventListener('hashchange', () => navigate(location.hash, true));

  function loadView(view) {
    // 离开任务页就停掉轮询：面板切走了还在后台打上游，是最容易忘的泄漏。
    if (view !== 'tasks') {
      stopTaskAuto();
      stopTaskSync();
    }
    // 模型页同样不该在切走后继续轮询。
    if (view !== 'models') stopModelsAuto();
    if (view !== 'overview') stopQuotaAuto();
    if (view === 'overview') { loadOverview(); loadUsage(); startQuotaAuto(); }
    if (view === 'accounts') loadAccounts();
    if (view === 'models') { loadModels(); startModelsAuto(); }
    if (view === 'api') loadApiDocs();
    if (view === 'voices') loadVoices();
    if (view === 'tasks') loadTasks();
    if (view === 'signin') loadSignin();
    if (view === 'logs') loadLogs();
    if (view === 'probes') loadProbes();
    if (view === 'settings') loadConfig();
  }

  // ---------- 概览 ----------

  async function loadOverview(fresh = false) {
    try {
      const d = await api('/panel/api/overview');
      $('#ver').textContent = 'v' + d.version;
      renderStats(d);
      renderEndpoints(d);
      loadQuota(fresh);
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function renderStats(d) {
    const box = $('#stats');
    box.textContent = '';
    const today = d.today || {};
    const all = d.all_time || {};
    const mediaToday = d.media_today || {};
    const mediaAll = d.media_all_time || {};
    const items = [
      { k: '账号', v: `${(d.accounts && d.accounts.enabled) || 0}/${(d.accounts && d.accounts.total) || 0}`, s: ((d.accounts && d.accounts.cooling) || 0) + ' 个冷却中' },
      { k: '今日请求', v: fmtNum(today.requests), s: (today.errors || 0) + ' 次失败' },
      { k: '今日 Token', v: fmtNum((today.prompt_tokens || 0) + (today.output_tokens || 0)), s: `入 ${fmtNum(today.prompt_tokens)} / 出 ${fmtNum(today.output_tokens)}` },
      // 媒体调用没有 token，单独一张卡；否则图片请求会把"今日 Token"拉低而请求数暴涨。
      { k: '今日媒体', v: fmtNum(mediaToday.requests), s: `图片/视频/音频 · ${mediaToday.errors || 0} 次失败` },
      { k: '累计请求', v: fmtNum(all.requests), s: `累媒 ${fmtNum(mediaAll.requests)} 次 · 缓存 ${fmtNum(all.cached_tokens)} tok` },
    ];
    for (const it of items) {
      const card = el('div', 'stat');
      card.appendChild(el('div', 'k', it.k));
      card.appendChild(el('div', 'v', it.v));
      card.appendChild(el('div', 's', it.s));
      box.appendChild(card);
    }
  }

  function renderEndpoints(d) {
    const box = $('#endpoints');
    box.textContent = '';
    const origin = location.origin;
    const rows = [
      ['OpenAI 兼容', origin + '/v1/chat/completions'],
      ['Anthropic 直通', origin + '/v1/messages'],
      ['模型列表', origin + '/v1/models'],
      ['健康检查', origin + '/healthz'],
      ['上游', d.base_url || '—'],
      ['调度策略', d.strategy || '—'],
      ['运行时长', fmtDuration((d.uptime_seconds || 0) * 1000)],
    ];
    for (const [k, v] of rows) {
      const row = el('div', 'kv');
      row.appendChild(el('span', 'k', k));
      row.appendChild(el('span', 'v mono', v));
      box.appendChild(row);
    }
  }

  // 账号额度：三组池子并列（图片免费次数 / token plan + 积分 / 5h·周窗口）。
  // 它们互不换算，也**不能**合并成一个"总余额"—— 单位与失效条件都不同。
  //
  // 自动重置/自动刷新：
  //   - 每 1s 更新「X 后重置」倒计时；
  //   - 窗口到点先把该行已用归零（旧快照的百分比作废），再用 fresh=1
  //     穿透服务端 60s 缓存拉一次上游新窗口；
  //   - 概览停留期间每 60s 自动刷新一次；离开概览即停（同任务/模型轮询纪律）。
  let quotaLoading = false;
  let quotaAgain = false;
  let quotaFreshTimer = null;

  function stopQuotaAuto() {
    if (state.quotaTimer) {
      clearInterval(state.quotaTimer);
      state.quotaTimer = null;
    }
    if (quotaFreshTimer) {
      clearTimeout(quotaFreshTimer);
      quotaFreshTimer = null;
    }
  }

  function startQuotaAuto() {
    if (state.quotaTimer) return;
    state.quotaTimer = setInterval(tickQuota, 1000);
  }

  function scheduleQuotaFresh(delay) {
    if (quotaFreshTimer) return;
    quotaFreshTimer = setTimeout(() => {
      quotaFreshTimer = null;
      if (state.view === 'overview') loadQuota(true);
    }, delay);
  }

  function tickQuota() {
    if (state.view !== 'overview') return;
    const now = Date.now();
    let needFresh = false;
    $$('#quota-list .quota-row[data-end]').forEach((row) => {
      const end = Number(row.dataset.end) || 0;
      if (!end) return;
      const left = row.querySelector('.q-left');
      const pctEl = row.querySelector('.q-pct');
      const fill = row.querySelector('.q-bar > i');
      if (now < end) {
        if (left) left.textContent = ` · ${fmtLeft((end - now) / 1000)} 后重置`;
        return;
      }
      // 到点：旧快照的已用百分比作废，先归零，再用 fresh 拉上游确认。
      if (left) left.textContent = ' · 已重置';
      if (pctEl) pctEl.textContent = '0%';
      if (fill) fill.style.width = '0%';
      const bar = row.querySelector('.q-bar');
      if (bar) bar.classList.remove('warn');
      const key = row.dataset.key || '';
      if (key && !state.quotaResetFired.has(key)) {
        state.quotaResetFired.add(key);
        needFresh = true;
      }
    });
    if (needFresh) scheduleQuotaFresh(1200);
    if (now - state.quotaLastLoad >= 60000) loadQuota(false);
  }

  async function loadQuota(fresh = false) {
    const card = $('#quota-card');
    if (!card) return;
    if (quotaLoading) {
      if (fresh) quotaAgain = true;
      return;
    }
    quotaLoading = true;
    try {
      const d = await api('/panel/api/quota' + (fresh ? '?fresh=1' : ''));
      renderQuota(d);
    } catch (err) {
      if (err.status === 401) { stopQuotaAuto(); return showGate(); }
      card.hidden = false;
      const box = $('#quota-list');
      box.textContent = '';
      box.appendChild(el('div', 'q-err', '额度读取失败：' + err.message));
    } finally {
      // 失败也要记时间：否则 tick 每秒重试一次，把抖动放大成请求风暴。
      state.quotaLastLoad = Date.now();
      quotaLoading = false;
      if (quotaAgain) {
        quotaAgain = false;
        setTimeout(() => { if (state.view === 'overview') loadQuota(true); }, 800);
      }
    }
  }

  // pctNum 把上游的 "12%" / 12 归一成数字；解析不出来的返回 null（不假装是 0）。
  const pctNum = (s) => {
    const m = String(s == null ? '' : s).match(/-?\d+(?:\.\d+)?/);
    return m ? Number(m[0]) : null;
  };

  const bar = (pct, warn) => {
    const wrap = el('div', 'q-bar' + (warn ? ' warn' : ''));
    const fill = el('i');
    const v = pct == null ? 0 : Math.max(0, Math.min(100, pct));
    fill.style.width = v + '%';
    wrap.appendChild(fill);
    return wrap;
  };

  const fmtDay = (ms) => {
    const n = Number(ms) || 0;
    if (!n) return '';
    const d = new Date(n);
    if (isNaN(d)) return '';
    const p = (x) => String(x).padStart(2, '0');
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`;
  };

  const fmtNumTight = (n) => {
    n = Number(n) || 0;
    if (n >= 1e8) return (n / 1e8).toFixed(2) + ' 亿';
    if (n >= 1e4) return (n / 1e4).toFixed(1) + ' 万';
    return n.toFixed(0);
  };

  function windowRow(label, pctStr, endMs, key) {
    const row = el('div', 'quota-row');
    row.appendChild(el('span', 'q-k', label));
    let p = pctNum(pctStr);
    const end = Number(endMs) || 0;
    const passed = end > 0 && Date.now() >= end;
    if (passed) p = 0; // 已过重置点：旧快照的已用百分比不再可信
    row.appendChild(bar(p, p != null && p >= 90));
    const v = el('span', 'q-v mono');
    v.appendChild(el('span', 'q-pct', p == null ? '—' : p + '%'));
    const left = el('span', 'q-left');
    if (end) {
      row.dataset.end = String(end);
      row.dataset.key = key + ':' + end;
      left.textContent = passed
        ? ' · 已重置'
        : ` · ${fmtLeft((end - Date.now()) / 1000)} 后重置`;
    }
    v.appendChild(left);
    row.appendChild(v);
    return row;
  }

  function quotaBlock(q) {
    const wrap = el('div', 'q-block');
    const plan = q.plan || {};
    const m = plan.membership;

    const head = el('div', 'q-head');
    head.appendChild(el('span', 'q-name', q.label || q.id));
    if (m) {
      const tag = el('span', 'q-tag');
      const exp = fmtDay(m.expires_at_ms);
      if (m.tier) {
        tag.textContent = exp ? `${m.tier} 套餐 · ${exp} 到期` : `${m.tier} 套餐`;
      } else {
        // 免费账号：plan_name 可能是"免费"，也可能是空串。
        tag.textContent = m.plan_name ? String(m.plan_name) : '无 token plan';
      }
      head.appendChild(tag);
    }
    wrap.appendChild(head);

    // token plan 与积分：同一端点取回，但显示成两个独立数字（单位不同）。
    // 免费账号两者都可能为空 —— 空就不显示，不编 0。
    if (m) {
      const grid = el('div', 'q-metrics');
      if (m.has_token_plan) {
        const tp = el('div', 'q-metric');
        tp.appendChild(el('span', 'q-metric-k', 'token plan 余额'));
        tp.appendChild(el('span', 'q-metric-v', fmtNumTight(m.tp_remains)));
        grid.appendChild(tp);
      }
      if (m.credit_total !== '' && m.credit_total != null) {
        const cr = el('div', 'q-metric');
        cr.appendChild(el('span', 'q-metric-k', '积分余额'));
        cr.appendChild(el('span', 'q-metric-v', String(m.credit_total)));
        grid.appendChild(cr);
      }
      if (grid.childNodes.length) wrap.appendChild(grid);
      if (m.has_token_plan && (m.credit_free || m.credit_paid)) {
        wrap.appendChild(el('div', 'q-sub', `其中免费 ${m.credit_free || 0} · 购买 ${m.credit_paid || 0}`));
      }
    } else if (plan.membership_error) {
      wrap.appendChild(el('div', 'q-err', '套餐/积分读取失败：' + plan.membership_error));
    }

    // 5 小时 / 周窗口：频控百分比，不是余额。只有真的有 token plan 才有窗口。
    const w = plan.window;
    if (m && m.has_token_plan && w) {
      wrap.appendChild(windowRow('5 小时窗口', w.interval_used_percent, w.interval_end_ms, q.id + ':5h'));
      wrap.appendChild(windowRow('周窗口', w.weekly_used_percent, w.weekly_end_ms, q.id + ':week'));
    } else if (m && m.has_token_plan && plan.window_error) {
      wrap.appendChild(el('div', 'q-sub', '窗口用量不可用：' + plan.window_error));
    }

    // 图片免费次数：老的次数池，活动期才有意义。
    if (q.error) {
      wrap.appendChild(el('div', 'q-err', '图片额度读取失败：' + q.error));
    } else if (q.total != null) {
      const total = Number(q.total) || 0;
      const used = Number(q.used) || 0;
      const row = el('div', 'quota-row');
      row.appendChild(el('span', 'q-k', '图片免费次数'));
      row.appendChild(bar(total > 0 ? (used / total) * 100 : 0));
      row.appendChild(el('span', 'q-v mono', `已用 ${used} / ${total}　剩余 ${Number(q.remaining) || 0}`));
      wrap.appendChild(row);
    }
    return wrap;
  }

  function renderQuota(d) {
    const card = $('#quota-card');
    const box = $('#quota-list');
    const list = (d && d.accounts) || [];
    if (!card || !box) return;
    if (!list.length) {
      card.hidden = true;
      return;
    }
    card.hidden = false;
    box.textContent = '';
    for (const q of list) {
      box.appendChild(quotaBlock(q));
    }
    const note = $('#quota-note');
    if (note) {
      const live = list.filter((q) => q.plan && q.plan.membership).length;
      note.textContent = live
        ? `${live} 个账号 · 三组池子互不换算`
        : d.any_active
          ? '限时免费 · 按次数计'
          : '当前不在免费活动期';
    }
  }

  async function loadUsage() {
    try {
      const d = await api('/panel/api/usage?days=14');
      renderChart(d.series || []);
    } catch (err) {
      if (err.status === 401) return showGate();
    }
  }

  function renderChart(series) {
    const box = $('#chart');
    box.textContent = '';
    if (!series.length) {
      box.appendChild(el('div', 'empty', '暂无用量数据'));
      return;
    }
    // 柱高按「文本请求 + 媒体调用」合计：只看 total.requests 时，
    // 纯出图的一天会显示成空柱。
    const sum = (v) => {
      const t = (v.total && v.total.requests) || 0;
      const m = (v.media_total && v.media_total.requests) || 0;
      return { t, m, all: t + m };
    };
    const max = Math.max(1, ...series.map((s) => sum(s).all));
    const today = new Date().toISOString().slice(5, 10);
    for (const s of series) {
      const { t: req, m: media, all: total } = sum(s);
      const col = el('div', 'bar-col');
      if (s.date && s.date.slice(5) === today) col.classList.add('on');
      const bar = el('div', 'bar');
      const h = Math.max(2, Math.round((total / max) * 108));
      bar.style.height = h + 'px';
      bar.title = `${s.date}：文本 ${req} 次 · 媒体 ${media} 次`;
      col.appendChild(bar);
      col.appendChild(el('div', 'bar-label', s.date ? s.date.slice(5) : ''));
      box.appendChild(col);
    }
  }

  $('#refresh-overview').addEventListener('click', () => { loadOverview(true); loadUsage(); });

  $('#probe-btn').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    btn.textContent = '自检中…';
    try {
      const d = await api('/panel/api/probe', { method: 'POST', body: '{}' });
      if (d.ok) toast(`上游正常 · ${d.model} · ${d.latency_ms}ms`);
      else toast('上游异常：' + d.message, true);
    } catch (err) {
      toast(err.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = '连通性自检';
    }
  });

  // ---------- 账号 ----------

  async function loadAccounts() {
    try {
      const d = await api('/panel/api/accounts');
      state.accounts = d.accounts || [];
      renderAccounts();
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function renderAccounts() {
    const box = $('#accounts-table');
    box.textContent = '';
    if (!state.accounts.length) {
      box.appendChild(el('div', 'empty', '还没有账号。点右上角「添加账号」，用设备授权扫码登录，或粘贴 auth.json 里的 refresh_token。'));
      return;
    }
    const table = el('table');
    const thead = el('thead');
    const htr = el('tr');
    ['状态', '账号', 'Token', '过期', '用量', '操作'].forEach((h) => htr.appendChild(el('th', '', h)));
    thead.appendChild(htr);
    table.appendChild(thead);

    const tbody = el('tbody');
    for (const a of state.accounts) {
      const tr = el('tr');

      // 状态
      const tdState = el('td');
      if (a.disabled) tdState.appendChild(el('span', 'badge', '已停用'));
      else if (a.cooldown_left_sec > 0) tdState.appendChild(el('span', 'badge warn', '冷却 ' + fmtLeft(a.cooldown_left_sec)));
      else if (a.expired) tdState.appendChild(el('span', 'badge warn', 'token 过期'));
      else if (a.last_error) tdState.appendChild(el('span', 'badge err', '异常'));
      else tdState.appendChild(el('span', 'badge ok', '可用'));
      // 402 是账号+模型维度的：整号可用不代表所有模型都能用（普号未开放 M4）。
      if (a.billing && Object.keys(a.billing).length) {
        const parts = Object.entries(a.billing)
          .sort((x, y) => y[1] - x[1])
          .slice(0, 3)
          .map(([scope, left]) => scope.replace(/^(tool|video):/, '') + ' 冷却 ' + fmtLeft(left));
        tdState.appendChild(el('div', 'muted small nowrap', parts.join(' · ')));
      }
      tr.appendChild(tdState);

      // 账号
      const tdName = el('td');
      tdName.appendChild(el('div', '', a.label || a.id));
      // 名称和 ID 相同时不重复显示，避免一列里出现两行一模一样的字。
      if (a.label && a.label !== a.id) {
        const sub = el('div', 'muted small mono', a.id + (a.user_id ? ' · ' + a.user_id : ''));
        tdName.appendChild(sub);
      }
      if (a.last_error) tdName.appendChild(el('div', 'small', a.last_error)).style.color = 'var(--err)';
      tr.appendChild(tdName);

      // Token
      const tdTok = el('td', 'mono');
      tdTok.textContent = a.masked_token || '—';
      tdTok.appendChild(el('div', 'muted small', a.has_refresh ? '有 refresh' : '无 refresh'));
      tr.appendChild(tdTok);

      // 过期
      const tdExp = el('td');
      tdExp.appendChild(el('div', 'small', a.expires_at || '长期'));
      tdExp.appendChild(el('div', 'muted small', a.expires_in_sec > 0 ? '剩 ' + fmtLeft(a.expires_in_sec) : '—'));
      tr.appendChild(tdExp);

      // 用量
      const tdUse = el('td', 'num');
      tdUse.textContent = fmtNum(a.request_count) + ' 次';
      tdUse.appendChild(el('div', 'muted small', '入 ' + fmtNum(a.prompt_tokens) + ' / 出 ' + fmtNum(a.output_tokens)));
      tr.appendChild(tdUse);

      // 操作
      const tdOps = el('td');
      const ops = el('div');
      ops.style.display = 'flex';
      ops.style.gap = '4px';
      ops.style.flexWrap = 'wrap';

      ops.appendChild(opBtn('测试', async () => {
        toast('正在测试…');
        try {
          const r = await api(`/panel/api/accounts/${encodeURIComponent(a.id)}/test`, { method: 'POST', body: '{}' });
          if (r.ok) toast(`可用 · ${r.latency_ms}ms · 回复：${(r.reply || '').slice(0, 30)}`);
          else toast('失败：' + r.message, true);
          loadAccounts();
        } catch (err) { toast(err.message, true); }
      }));

      ops.appendChild(opBtn(a.disabled ? '启用' : '停用', async () => {
        try {
          await api(`/panel/api/accounts/${encodeURIComponent(a.id)}/toggle`, { method: 'POST', body: '{}' });
          toast(a.disabled ? '已启用' : '已停用');
          loadAccounts();
        } catch (err) { toast(err.message, true); }
      }));

      ops.appendChild(opBtn('改名', async () => {
        const name = prompt('账号名称（最多 40 字）', a.label || a.id);
        if (name === null) return;
        try {
          await api(`/panel/api/accounts/${encodeURIComponent(a.id)}/label`, {
            method: 'POST',
            body: JSON.stringify({ label: name }),
          });
          toast('已改名');
          loadAccounts();
        } catch (err) { toast(err.message, true); }
      }));

      ops.appendChild(opBtn('清冷却', async () => {
        try {
          await api(`/panel/api/accounts/${encodeURIComponent(a.id)}/reset`, { method: 'POST', body: '{}' });
          toast('已清除冷却与错误');
          loadAccounts();
        } catch (err) { toast(err.message, true); }
      }));

      const del = opBtn('删除', async () => {
        if (!confirm(`确定删除账号 ${a.label || a.id}？\n这会同时尝试撤销服务端 refresh_token。`)) return;
        try {
          await api(`/panel/api/accounts/${encodeURIComponent(a.id)}/remove`, { method: 'POST', body: '{}' });
          toast('已删除');
          loadAccounts();
        } catch (err) { toast(err.message, true); }
      });
      del.className = 'btn btn-ghost btn-danger';
      ops.appendChild(del);

      tdOps.appendChild(ops);
      tr.appendChild(tdOps);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    box.appendChild(table);
  }

  function opBtn(label, onClick) {
    const b = el('button', 'btn btn-ghost', label);
    b.style.padding = '4px 8px';
    b.style.fontSize = '12px';
    b.addEventListener('click', onClick);
    return b;
  }

  $('#refresh-accounts').addEventListener('click', loadAccounts);

  // ---------- 添加账号 ----------

  function openModal() {
    $('#modal').hidden = false;
    $('#modal-err').hidden = true;
    $('#device-box').hidden = true;
    $('#device-code').textContent = '————';
    $('#device-status').textContent = '等待授权…';
  }

  function closeModal() {
    $('#modal').hidden = true;
    stopPolling();
  }

  $('#add-account').addEventListener('click', openModal);
  $('#modal-close').addEventListener('click', closeModal);
  $('#modal').addEventListener('click', (e) => { if (e.target === $('#modal')) closeModal(); });

  $$('#add-tabs .tab').forEach((tab) => {
    tab.addEventListener('click', () => {
      $$('#add-tabs .tab').forEach((t) => t.classList.toggle('active', t === tab));
      $$('.tab-panel').forEach((p) => p.classList.toggle('active', p.id === 'tab-' + tab.dataset.tab));
    });
  });

  function stopPolling() {
    if (state.pollTimer) {
      clearInterval(state.pollTimer);
      state.pollTimer = null;
    }
  }

  $('#device-start').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    stopPolling();
    try {
      const d = await api('/panel/api/accounts/device/start', { method: 'POST', body: '{}' });
      $('#device-box').hidden = false;
      $('#device-code').textContent = d.user_code;
      const link = $('#device-link');
      link.href = d.verification_uri_complete || d.verification_uri;
      $('#device-status').textContent = `请在浏览器确认授权（${Math.round(d.expires_in / 60)} 分钟内有效）`;
      window.open(link.href, '_blank', 'noopener');

      const interval = Math.max(2, d.interval || 3) * 1000;
      let polls = 0;
      state.pollTimer = setInterval(async () => {
        polls++;
        if (polls > 100) { stopPolling(); $('#device-status').textContent = '轮询超时，请重新生成'; return; }
        try {
          const r = await api('/panel/api/accounts/device/poll?code=' + encodeURIComponent(d.device_code));
          if (r.status === 'ok') {
            stopPolling();
            $('#device-status').textContent = '授权成功，账号已加入池';
            toast('账号已添加');
            closeModal();
            loadAccounts();
          } else if (r.status === 'pending') {
            $('#device-status').textContent = '等待在浏览器确认…';
          } else if (r.status === 'slow_down') {
            $('#device-status').textContent = '服务端要求降频，稍候…';
          } else if (r.status === 'expired') {
            stopPolling();
            $('#device-status').textContent = r.message || '授权已过期';
          } else if (r.status === 'error') {
            stopPolling();
            const box = $('#modal-err');
            box.textContent = r.message || '授权失败';
            box.hidden = false;
          }
        } catch (err) {
          stopPolling();
          const box = $('#modal-err');
          box.textContent = err.message;
          box.hidden = false;
        }
      }, interval);
    } catch (err) {
      const box = $('#modal-err');
      box.textContent = err.message;
      box.hidden = false;
    } finally {
      btn.disabled = false;
    }
  });

  $('#import-submit').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    const box = $('#modal-err');
    box.hidden = true;
    const refresh = $('#import-refresh').value.trim();
    const access = $('#import-access').value.trim();
    const label = $('#import-label').value.trim();
    if (!refresh && !access) {
      box.textContent = '至少填一个 token';
      box.hidden = false;
      return;
    }
    btn.disabled = true;
    btn.textContent = '导入中…';
    try {
      await api('/panel/api/accounts/import', {
        method: 'POST',
        body: JSON.stringify({ refresh_token: refresh, access_token: access, label }),
      });
      toast('导入成功');
      $('#import-refresh').value = '';
      $('#import-access').value = '';
      $('#import-label').value = '';
      closeModal();
      loadAccounts();
    } catch (err) {
      box.textContent = err.message;
      box.hidden = false;
    } finally {
      btn.disabled = false;
      btn.textContent = '导入';
    }
  });

  // ---------- 模型 ----------

  // 服务端按上游 ttl（当前 5 分钟）自动同步模型目录；页面停留时每分钟跟上一次，
  // 否则"上游加了模型"要手动点刷新才看得见，等于没自动更新。
  let modelsTimer = null;

  function stopModelsAuto() {
    if (modelsTimer) {
      clearInterval(modelsTimer);
      modelsTimer = null;
    }
  }

  function startModelsAuto() {
    stopModelsAuto();
    modelsTimer = setInterval(() => {
      if (state.view === 'models') loadModels();
    }, 60000);
  }

  async function loadModels() {
    try {
      const d = await api('/panel/api/models');
      const box = $('#models-body');
      box.textContent = '';

      const table = el('table');
      const thead = el('thead');
      const htr = el('tr');
      ['模型', '类型', '上下文', '最大输出', '思考', '默认'].forEach((h) => htr.appendChild(el('th', '', h)));
      thead.appendChild(htr);
      table.appendChild(thead);

      // 类别与端点一一对应：徽章表达的是"该发哪个接口"，不是"好坏"。
      const KIND = {
        chat: ['对话', 'badge ok'],
        image: ['图片', 'badge accent'],
        video: ['视频', 'badge'],
      };
      const tbody = el('tbody');
      // 小窗口里表格第 4 行会被折到首屏外（用户以为"没有新模型"），
      // 把各类数量写进标题下的说明里：不用滚动也看得到对话模型到底几个。
      const counts = { chat: 0, image: 0, video: 0 };
      for (const m of d.models || []) counts[m.type] = (counts[m.type] || 0) + 1;
      const sub = $('#models-sub');
      if (sub) sub.textContent = `对外能力面：对话 ${counts.chat} · 图片 ${counts.image} · 视频 ${counts.video}，及各自别名（共 ${d.catalog_total || (d.models || []).length} 个条目）`;
      for (const m of d.models || []) {
        const tr = el('tr');
        const tdID = el('td', 'mono nowrap', m.id);
        if (m.aliases && m.aliases.length) {
          tdID.appendChild(el('div', 'muted small nowrap', '别名 ' + m.aliases.join(' / ')));
        }
        tr.appendChild(tdID);

        const tdKind = el('td');
        const kind = KIND[m.type] || KIND.chat;
        tdKind.appendChild(el('span', kind[1], kind[0]));
        tr.appendChild(tdKind);

        // 媒体模型没有上下文/思考这些概念，用「—」而不是 0 或"未知"。
        tr.appendChild(el('td', 'num', m.context_window ? fmtNum(m.context_window) : '—'));
        tr.appendChild(el('td', 'num', m.max_output ? fmtNum(m.max_output) : '—'));
        const tdThink = el('td');
        if (m.thinking === 'forced_adaptive') tdThink.appendChild(el('span', 'badge warn', '强制自适应'));
        else if (m.thinking === 'switchable') tdThink.appendChild(el('span', 'badge ok', '可开关'));
        else tdThink.textContent = '—';
        tr.appendChild(tdThink);
        const tdDef = el('td');
        if (m.id === d.default) tdDef.appendChild(el('span', 'badge accent', '默认'));
        tr.appendChild(tdDef);
        tbody.appendChild(tr);
      }
      table.appendChild(tbody);
      box.appendChild(table);

      const aliasWrap = el('div');
      aliasWrap.style.marginTop = '16px';
      aliasWrap.appendChild(el('div', 'muted small', '别名映射：'));
      const alias = el('div', 'mono small');
      alias.style.marginTop = '6px';
      const entries = Object.entries(d.aliases || {});
      alias.textContent = entries.length ? entries.map(([k, v]) => `${k} → ${v}`).join('   ·   ') : '（无）';
      aliasWrap.appendChild(alias);
      box.appendChild(aliasWrap);

      // 来源行：同步失败时用户看得到"现在是内置快照"，不用去翻日志。
      const sync = el('div', 'muted small');
      sync.style.marginTop = '10px';
      if (d.catalog_source === 'upstream' && d.catalog_updated_at) {
        sync.textContent = `对话模型清单自动同步自上游目录（${new Date(d.catalog_updated_at * 1000).toLocaleString()}），共 ${d.catalog_total} 个条目`;
      } else {
        sync.textContent = '当前是内置快照：上游目录尚未同步成功，服务端会按间隔自动重试';
      }
      box.appendChild(sync);
      return counts;
    } catch (err) {
      if (err.status === 401) { stopModelsAuto(); showGate(); return null; }
      toast(err.message, true);
      return null;
    }
  }

  // 「刷新」必须真的去上游拉一次目录（POST /panel/api/models/refresh）：
  // 只重读服务端内存快照的话，上游刚加的模型最多要等一个 ttl 才看得见。
  $('#refresh-models').addEventListener('click', async () => {
    const btn = $('#refresh-models');
    btn.disabled = true;
    try {
      const res = await api('/panel/api/models/refresh', { method: 'POST' });
      const counts = await loadModels();
      if (counts) {
        // 即使上游目录没变化也要给回执：否则点「刷新」什么都不发生，
        // 加上新模型可能排在首屏外，看起来就像刷新无效。
        const tail = res && res.changed ? '，已更新' : '';
        toast(`已向上游同步：对话 ${counts.chat} · 图片 ${counts.image} · 视频 ${counts.video}${tail}`);
      }
    } catch (err) {
      if (err.status === 401) { stopModelsAuto(); return showGate(); }
      toast(err.message, true);
      await loadModels();
    } finally {
      btn.disabled = false;
    }
  });

  // ---------- 任务 ----------

  // 六态与上游视频协议一致；未知状态由网关收敛成 running 并标 unnormalized。
  const TASK_STATE = {
    queued: ['排队中', 'badge'],
    running: ['进行中', 'badge accent'],
    succeeded: ['已完成', 'badge ok'],
    failed: ['失败', 'badge err'],
    expired: ['已过期', 'badge warn'],
    cancelled: ['已取消', 'badge warn'],
  };
  const TASK_TERMINAL = ['succeeded', 'failed', 'expired', 'cancelled'];

  let taskTimer = null;
  let taskSyncTimer = null;

  async function loadTasks() {
    try {
      const d = await api('/panel/api/tasks?limit=200');
      state.tasks = d.items || [];
      renderTasks(state.tasks);
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function renderTasks(items) {
    const box = $('#tasks-body');
    box.textContent = '';
    if (!items.length) {
      box.appendChild(el('div', 'empty', '还没有任务。通过 /v1/contents/generations/tasks 提交的异步任务会出现在这里。'));
      return;
    }
    const table = el('table');
    const thead = el('thead');
    const htr = el('tr');
    ['创建', '任务 ID', '模型', '状态', '参数', '更新', '操作'].forEach((h) => htr.appendChild(el('th', '', h)));
    thead.appendChild(htr);
    table.appendChild(thead);

    const tbody = el('tbody');
    for (const t of items) {
      const tr = el('tr');
      tr.appendChild(el('td', 'num small', fmtClock(t.created_at ? new Date(t.created_at * 1000).toISOString() : '')));

      const tdID = el('td', 'mono small', t.id);
      tdID.style.maxWidth = '180px';
      tdID.style.overflow = 'hidden';
      tdID.style.textOverflow = 'ellipsis';
      tr.appendChild(tdID);

      tr.appendChild(el('td', 'mono small', t.client_model || t.upstream_model || '—'));

      const tdState = el('td');
      const [label, cls] = TASK_STATE[t.status] || [t.status || '未知', 'badge'];
      tdState.appendChild(el('span', cls, label));
      if (t.unnormalized_status) tdState.appendChild(el('span', 'badge warn', '未归一'));
      tr.appendChild(tdState);

      const p = t.params || {};
      const bits = [];
      if (p.resolution) bits.push(p.resolution);
      if (p.ratio) bits.push(p.ratio);
      if (p.duration) bits.push(p.duration + 's');
      tr.appendChild(el('td', 'small muted', bits.join(' · ') || '—'));

      const tdUpd = el('td', 'small muted');
      tdUpd.textContent = t.updated_at ? fmtClock(new Date(t.updated_at * 1000).toISOString()) : '—';
      if (t.error_message) {
        tdUpd.appendChild(el('div', 'small', t.error_message.slice(0, 60))).style.color = 'var(--err)';
      }
      tr.appendChild(tdUpd);

      const tdOps = el('td');
      const ops = el('div');
      ops.style.display = 'flex';
      ops.style.gap = '4px';

      if (!TASK_TERMINAL.includes(t.status)) {
        ops.appendChild(opBtn('同步', async () => {
          try {
            await api(`/panel/api/tasks/${encodeURIComponent(t.id)}/sync`, { method: 'POST', body: '{}' });
            toast('已同步上游状态');
          } catch (err) {
            toast(err.message, true);
          }
          loadTasks();
        }));
      } else {
        if (t.video_url) {
          const a = el('a', 'btn btn-ghost', '产物');
          a.href = t.video_url;
          a.target = '_blank';
          a.rel = 'noopener';
          a.style.padding = '4px 8px';
          a.style.fontSize = '12px';
          ops.appendChild(a);
        }
        const del = opBtn('删除', async () => {
          if (!confirm(`删除任务 ${t.id} 的本地记录？`)) return;
          try {
            await api(`/panel/api/tasks/${encodeURIComponent(t.id)}/delete`, { method: 'POST', body: '{}' });
            toast('已删除');
          } catch (err) {
            toast(err.message, true);
          }
          loadTasks();
        });
        del.className = 'btn btn-ghost btn-danger';
        ops.appendChild(del);
      }

      tdOps.appendChild(ops);
      tr.appendChild(tdOps);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    box.appendChild(table);
  }

  function stopTaskAuto() {
    if (taskTimer) {
      clearInterval(taskTimer);
      taskTimer = null;
    }
    const cb = $('#task-auto');
    if (cb) cb.checked = false;
  }

  function stopTaskSync() {
    if (taskSyncTimer) {
      clearInterval(taskSyncTimer);
      taskSyncTimer = null;
    }
    const cb = $('#task-auto-sync');
    if (cb) cb.checked = false;
  }

  // 自动同步：只推非终态的任务，且一次最多 5 个 —— 面板的轮询不该变成
  // 对上游的请求放大（每个任务一次上游往返）。
  async function syncRunningTasks() {
    const running = (state.tasks || []).filter((t) => !TASK_TERMINAL.includes(t.status));
    if (!running.length) return;
    for (const t of running.slice(0, 5)) {
      try {
        await api(`/panel/api/tasks/${encodeURIComponent(t.id)}/sync`, { method: 'POST', body: '{}' });
      } catch { /* 单个失败不打断整轮，下一轮还会试 */ }
    }
    loadTasks();
  }

  $('#refresh-tasks').addEventListener('click', loadTasks);
  $('#task-auto').addEventListener('change', (e) => {
    stopTaskAuto();
    if (e.currentTarget.checked) taskTimer = setInterval(loadTasks, 3000);
  });
  $('#task-auto-sync').addEventListener('change', (e) => {
    stopTaskSync();
    if (e.currentTarget.checked) {
      syncRunningTasks();
      taskSyncTimer = setInterval(syncRunningTasks, 15000);
    }
  });

  // ---------- 签到 ----------

  const SIGNIN_STATE = {
    1: ['未到', 'badge'],
    2: ['可领', 'badge accent'],
    3: ['已领', 'badge ok'],
  };

  async function loadSignin() {
    try {
      const d = await api('/panel/api/signin');
      renderSignin(d);
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function renderSignin(d) {
    const s = d.summary || {};

    $('#signin-auto').checked = !!d.auto;
    $('#signin-at').value = d.at || '';
    $('#signin-auto-note').textContent = d.auto
      ? `每天 ${d.at}（${d.timezone || 'Asia/Shanghai'}）自动签，进程内定时器`
      : '自动签到已关闭';

    const box = $('#signin-stats');
    box.textContent = '';
    const items = [
      { k: '账号', v: String(s.accounts || 0), s: `${s.claimed || 0} 个本次新领` },
      { k: '本次积分', v: String(s.points || 0), s: '签到积分 30 天有效' },
      { k: '连续天数', v: s.day_no ? '第 ' + s.day_no + ' 天' : '—', s: '满 7 天一轮，4000 分' },
      { k: '失败', v: String(s.failed || 0), s: '失败的号不影响其他号' },
    ];
    for (const it of items) {
      const card = el('div', 'stat');
      card.appendChild(el('div', 'k', it.k));
      card.appendChild(el('div', 'v', it.v));
      card.appendChild(el('div', 's', it.s));
      box.appendChild(card);
    }

    const wrap = $('#signin-body');
    wrap.textContent = '';
    const list = d.results || [];
    if (!list.length) {
      wrap.appendChild(el('div', 'empty', '还没有账号。先在「账号」页添加。'));
      return;
    }
    const table = el('table');
    const thead = el('thead');
    const htr = el('tr');
    ['状态', '账号', '今天', '本次', '说明'].forEach((h) => htr.appendChild(el('th', '', h)));
    thead.appendChild(htr);
    table.appendChild(thead);

    const tbody = el('tbody');
    for (const r of list) {
      const tr = el('tr');
      const tdOK = el('td');
      if (r.ok) tdOK.appendChild(el('span', 'badge ok', '正常'));
      else tdOK.appendChild(el('span', 'badge err', '失败'));
      tr.appendChild(tdOK);

      const tdName = el('td');
      tdName.appendChild(el('div', '', r.label || r.account_id));
      if (r.label && r.label !== r.account_id) tdName.appendChild(el('div', 'muted small mono', r.account_id));
      tr.appendChild(tdName);

      const tdToday = el('td');
      const [text, cls] = SIGNIN_STATE[r.today_status] || ['—', 'badge'];
      tdToday.appendChild(el('span', cls, r.day_no ? `第 ${r.day_no} 天 · ${text}` : text));
      tr.appendChild(tdToday);

      tr.appendChild(el('td', 'num', r.claimed ? '+' + r.points : '—'));

      const tdMsg = el('td', 'small');
      if (r.error) {
        tdMsg.textContent = r.error;
        tdMsg.style.color = 'var(--err)';
        tdMsg.style.maxWidth = '320px';
      } else {
        tdMsg.textContent = r.claimed ? '已领取' : (r.today_status === 3 ? '今日已签过' : '—');
        tdMsg.className = 'small muted';
      }
      tr.appendChild(tdMsg);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    wrap.appendChild(table);
  }

  $('#refresh-signin').addEventListener('click', loadSignin);

  $('#signin-claim').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    btn.disabled = true;
    btn.textContent = '签到中…';
    try {
      const d = await api('/panel/api/signin', { method: 'POST', body: '{}' });
      const s = d.summary || {};
      if (s.points > 0) toast(`签到成功 +${s.points} 积分`);
      else if (s.failed > 0) toast(`${s.failed} 个账号签到失败，见详情`, true);
      else toast('今日已签到');
      await loadSignin();
    } catch (err) {
      toast(err.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = '立即签到';
    }
  });

  $('#signin-save').addEventListener('click', async () => {
    const auto = $('#signin-auto').checked;
    const at = ($('#signin-at').value || '').trim();
    try {
      await api('/panel/api/config', {
        method: 'POST',
        body: JSON.stringify({ signin_auto: auto, signin_at: at || '00:10' }),
      });
      toast('已保存，1 分钟内生效');
      await loadSignin();
    } catch (err) {
      toast(err.message, true);
    }
  });

  // ---------- 日志 ----------

  async function loadLogs() {
    try {
      const d = await api('/panel/api/logs?limit=200');
      renderLogs(d.logs || []);
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function renderLogs(logs) {
    const box = $('#logs-body');
    box.textContent = '';
    if (!logs.length) {
      box.appendChild(el('div', 'empty', '还没有请求记录。'));
      return;
    }
    const table = el('table');
    const thead = el('thead');
    const htr = el('tr');
    ['时间', '模型', '状态', '耗时', 'Token', '账号', '来源', '错误'].forEach((h) => htr.appendChild(el('th', '', h)));
    thead.appendChild(htr);
    table.appendChild(thead);

    const tbody = el('tbody');
    for (const l of logs) {
      const tr = el('tr');
      tr.appendChild(el('td', 'num small', fmtClock(l.time)));
      const tdModel = el('td', 'mono small', l.model || '—');
      if (l.stream) tdModel.appendChild(el('span', 'badge', 'stream'));
      tr.appendChild(tdModel);

      const tdStatus = el('td');
      const code = l.status || 0;
      const cls = code === 0 ? 'err' : code < 400 ? 'ok' : code < 500 ? 'warn' : 'err';
      tdStatus.appendChild(el('span', 'badge ' + cls, code === 0 ? '未响应' : String(code)));
      tr.appendChild(tdStatus);

      tr.appendChild(el('td', 'num small', fmtDuration(l.duration_ms)));
      tr.appendChild(el('td', 'num small', `${fmtNum(l.prompt_tokens)} / ${fmtNum(l.output_tokens)}`));
      tr.appendChild(el('td', 'small', l.account || '—'));
      const tdSrc = el('td', 'small muted');
      tdSrc.textContent = (l.client_ip || '') + (l.ua ? ' · ' + l.ua.slice(0, 24) : '');
      tr.appendChild(tdSrc);

      const tdErr = el('td', 'small');
      if (l.error) {
        tdErr.textContent = l.error;
        tdErr.style.color = 'var(--err)';
        tdErr.style.maxWidth = '260px';
      } else {
        tdErr.textContent = '—';
      }
      tr.appendChild(tdErr);
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    box.appendChild(table);
  }

  function stopLogAuto() {
    if (state.logTimer) {
      clearInterval(state.logTimer);
      state.logTimer = null;
    }
    const cb = $('#log-auto');
    if (cb) cb.checked = false;
  }

  $('#refresh-logs').addEventListener('click', loadLogs);
  $('#log-auto').addEventListener('change', (e) => {
    stopLogAuto();
    if (e.currentTarget.checked) {
      state.logTimer = setInterval(loadLogs, 3000);
    }
  });

  // ---------- 实测档案 ----------

  async function loadProbes() {
    try {
      const d = await api('/panel/api/probes');
      renderProbes(d);
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function renderProbes(d) {
    const card = $('#probes-summary-card');
    const time = $('#probes-time');
    const sum = $('#probes-summary');
    const body = $('#probes-body');
    body.textContent = '';
    sum.textContent = '';
    if (d && d.summary) {
      card.hidden = false;
      time.textContent = d.generated_at || '';
      sum.textContent = d.summary;
      sum.style.marginTop = '6px';
    } else {
      card.hidden = true;
    }

    const sections = Array.isArray(d && d.sections) ? d.sections.slice() : [];
    if (d && d.cost) {
      sections.push({ title: '测试成本', note: d.cost.note, head: d.cost.head, rows: d.cost.rows });
    }
    for (const s of sections) {
      if (!s || !Array.isArray(s.head) || !Array.isArray(s.rows)) continue;
      const c = el('div', 'card');
      const head = el('div', 'card-head');
      head.appendChild(el('h3', '', s.title || ''));
      c.appendChild(head);
      if (s.note) {
        const p = el('p', 'muted small', s.note);
        p.style.margin = '-4px 0 10px';
        c.appendChild(p);
      }
      const wrap = el('div', 'table-wrap');
      const table = el('table');
      const thead = el('thead');
      const htr = el('tr');
      for (const h of s.head) htr.appendChild(el('th', '', h));
      thead.appendChild(htr);
      table.appendChild(thead);
      const tbody = el('tbody');
      for (const row of s.rows) {
        const tr = el('tr');
        for (const cell of row) tr.appendChild(el('td', '', cell));
        tbody.appendChild(tr);
      }
      table.appendChild(tbody);
      wrap.appendChild(table);
      c.appendChild(wrap);
      body.appendChild(c);
    }
  }

  $('#refresh-probes').addEventListener('click', loadProbes);

  // ---------- 设置 ----------

  async function loadConfig() {
    try {
      const d = await api('/panel/api/config');
      $('#cfg-api-key').value = '';
      $('#cfg-api-key').placeholder = d.api_key_masked ? `当前 ${d.api_key_masked}（留空不改）` : '未设置';
      $('#cfg-admin-password').value = '';
      $('#cfg-default-model').value = (d.defaults && d.defaults.model) || '';
      $('#cfg-max-tokens').value = (d.defaults && d.defaults.max_tokens) || '';
      $('#cfg-thinking').value = (d.defaults && d.defaults.thinking_policy) || 'auto';
      $('#cfg-strategy').value = (d.pool && d.pool.strategy) || 'weighted';
      $('#cfg-inflight').value = (d.pool && d.pool.max_in_flight) || '';
      $('#cfg-inflight-acct').value = (d.pool && d.pool.max_in_flight_per_account) || '';
      $('#cfg-aliases').value = JSON.stringify((d.models && d.models.aliases) || {}, null, 2);
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  $('#save-config').addEventListener('click', async (e) => {
    const btn = e.currentTarget;
    let aliases = null;
    try {
      aliases = JSON.parse($('#cfg-aliases').value || '{}');
    } catch {
      toast('别名不是合法 JSON', true);
      return;
    }
    const patch = {
      default_model: $('#cfg-default-model').value.trim(),
      max_tokens: Number($('#cfg-max-tokens').value) || 0,
      thinking_policy: $('#cfg-thinking').value,
      strategy: $('#cfg-strategy').value,
      max_in_flight: Number($('#cfg-inflight').value) || 0,
      max_in_flight_per_account: Number($('#cfg-inflight-acct').value) || 0,
      aliases,
    };
    const key = $('#cfg-api-key').value.trim();
    if (key) patch.api_key = key;
    const admin = $('#cfg-admin-password').value.trim();
    if (admin) patch.admin_password = admin;

    btn.disabled = true;
    btn.textContent = '保存中…';
    try {
      await api('/panel/api/config', { method: 'POST', body: JSON.stringify(patch) });
      if (key) {
        state.key = key;
        localStorage.setItem(KEY_STORE, key);
      }
      toast('已保存并生效');
    } catch (err) {
      toast(err.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = '保存';
    }
  });

  // ---------- 接口文档 ----------

  const METHOD_CLASS = { GET: 'ok', POST: 'accent', DELETE: 'err' };
  const methodBadge = (m) => el('span', 'method ' + (METHOD_CLASS[m] || 'accent'), m);

  async function loadApiDocs(force) {
    if (state.api && !force) { renderApiNav(); return; }
    try {
      const d = await api('/panel/api/endpoints');
      state.api = d.endpoints || [];
      if (!state.api.some((e) => e.id === state.apiSelected)) {
        state.apiSelected = state.api.length ? state.api[0].id : '';
      }
      renderApiNav();
      renderApiDetail();
    } catch (err) {
      if (err.status === 401) return showGate();
      toast(err.message, true);
    }
  }

  function filteredApi() {
    const q = ($('#api-search').value || '').trim().toLowerCase();
    const all = state.api || [];
    if (!q) return all;
    return all.filter((e) => {
      const params = (e.params || []).map((p) => p.name + ' ' + p.desc).join(' ');
      return [e.method, e.path, e.summary, e.group, params].join(' ').toLowerCase().includes(q);
    });
  }

  function renderApiNav() {
    const box = $('#api-nav');
    box.textContent = '';
    const list = filteredApi();
    if (!list.length) {
      box.appendChild(el('div', 'api-empty muted small', '没有匹配的端点'));
      return;
    }
    let group = '';
    for (const e of list) {
      if (e.group !== group) {
        box.appendChild(el('div', 'api-group', e.group));
        group = e.group;
      }
      const btn = el('button', 'api-item' + (e.id === state.apiSelected ? ' active' : ''));
      btn.type = 'button';
      btn.appendChild(methodBadge(e.method));
      btn.appendChild(el('span', 'api-path mono', e.path));
      btn.addEventListener('click', () => {
        state.apiSelected = e.id;
        renderApiNav();
        renderApiDetail();
      });
      box.appendChild(btn);
    }
  }

  function codeBlock(title, text) {
    const wrap = el('div', 'api-code');
    const head = el('div', 'api-code-head');
    head.appendChild(el('span', '', title));
    const btn = el('button', 'btn btn-sm', '复制');
    btn.type = 'button';
    btn.addEventListener('click', () => copyText(text));
    head.appendChild(btn);
    wrap.appendChild(head);
    const pre = el('pre', 'code-block');
    pre.textContent = text;
    wrap.appendChild(pre);
    return wrap;
  }

  function curlFor(e) {
    const lines = [`curl -X ${e.method} ${location.origin}${e.path}`];
    if (e.auth) lines.push('-H "Authorization: Bearer $KEY"');
    if (e.path.endsWith('/v1/audio/transcriptions')) {
      lines.push('-F "file=@sample.mp3" -F "model=whisper-1" -F "response_format=text"');
    } else if (e.body && !e.body.startsWith('multipart:')) {
      lines.push('-H "Content-Type: application/json"');
      lines.push(`-d '${e.body}'`);
    }
    return lines.join(' \\\n  ');
  }

  function renderApiDetail() {
    const box = $('#api-detail');
    box.textContent = '';
    const e = (state.api || []).find((x) => x.id === state.apiSelected);
    if (!e) {
      box.appendChild(el('p', 'muted', '选择左侧端点查看详情'));
      return;
    }

    const head = el('div', 'api-head');
    head.appendChild(methodBadge(e.method));
    head.appendChild(el('code', 'api-path', e.path));
    head.appendChild(el('span', e.auth ? 'badge ok' : 'badge', e.auth ? 'Bearer' : '免鉴权'));
    box.appendChild(head);
    box.appendChild(el('p', 'api-summary', e.summary));

    if (e.params && e.params.length) {
      box.appendChild(el('div', 'api-label', '参数'));
      const wrap = el('div', 'table-wrap');
      const t = el('table', 'api-params');
      const thead = el('thead');
      const htr = el('tr');
      ['字段', '类型', '必填', '说明'].forEach((h) => htr.appendChild(el('th', '', h)));
      thead.appendChild(htr);
      t.appendChild(thead);
      const tb = el('tbody');
      for (const p of e.params) {
        const tr = el('tr');
        // 参数名里的 _ / 允许断行：窄屏下 "response_format" 不会变成 "response_for mat"。
        tr.appendChild(el('td', 'mono', String(p.name).replace(/([_/])/g, '$1\u200B')));
        tr.appendChild(el('td', 'muted', p.type));
        const tdReq = el('td');
        tdReq.appendChild(el('span', p.required ? 'badge warn' : 'badge', p.required ? '必填' : '可选'));
        tr.appendChild(tdReq);
        tr.appendChild(el('td', '', p.desc));
        tb.appendChild(tr);
      }
      t.appendChild(tb);
      wrap.appendChild(t);
      box.appendChild(wrap);
    }

    if (e.body) box.appendChild(codeBlock('请求示例', e.body));
    if (e.resp) box.appendChild(codeBlock('响应示例', e.resp));
    if (e.notes && e.notes.length) {
      box.appendChild(el('div', 'api-label', '说明'));
      const ul = el('ul', 'api-notes');
      for (const n of e.notes) ul.appendChild(el('li', '', n));
      box.appendChild(ul);
    }
    box.appendChild(codeBlock('cURL', curlFor(e)));
  }

  async function copyText(text) {
    try {
      if (navigator.clipboard && window.isSecureContext) {
        await navigator.clipboard.writeText(text);
      } else {
        const ta = document.createElement('textarea');
        ta.value = text;
        ta.style.position = 'fixed';
        ta.style.opacity = '0';
        document.body.appendChild(ta);
        ta.select();
        document.execCommand('copy');
        ta.remove();
      }
      toast('已复制');
    } catch {
      toast('复制失败', true);
    }
  }

  // ---------- 音色 ----------

  async function loadVoices(force) {
    if (state.voices && !force) { renderVoiceTable(); return; }
    const box = $('#voice-table');
    box.textContent = '';
    box.appendChild(el('p', 'muted small', '加载中…'));
    try {
      const d = await api('/panel/api/voices');
      state.voices = d.voices || [];
      if (state.voiceSelected && !state.voices.some((v) => v.id === state.voiceSelected)) {
        state.voiceSelected = null;
      }
      renderVoiceTable();
      syncVoiceSide();
    } catch (err) {
      if (err.status === 401) return showGate();
      box.textContent = '';
      box.appendChild(el('p', 'err-text', '音色加载失败：' + err.message));
    }
  }

  function renderVoiceTable() {
    const box = $('#voice-table');
    box.textContent = '';
    const q = ($('#voice-search').value || '').trim().toLowerCase();
    const all = state.voices || [];
    const list = all.filter((v) => {
      if (!q) return true;
      return (v.id + ' ' + (v.name || '') + ' ' + (v.category || '')).toLowerCase().includes(q);
    });
    $('#voice-count').textContent = `${list.length} / ${all.length}`;
    if (!list.length) {
      box.appendChild(el('p', 'muted small', all.length ? '没有匹配的音色' : '暂无音色'));
      return;
    }

    const table = el('table', 'voice-table');
    const thead = el('thead');
    const htr = el('tr');
    ['voice_id', '名称', '类别'].forEach((h) => htr.appendChild(el('th', '', h)));
    thead.appendChild(htr);
    table.appendChild(thead);

    const tbody = el('tbody');
    for (const v of list) {
      const tr = el('tr', 'voice-row' + (v.id === state.voiceSelected ? ' active' : ''));
      tr.dataset.id = v.id;
      tr.appendChild(el('td', 'mono nowrap', v.id));
      tr.appendChild(el('td', '', v.name || '—'));
      const tdCat = el('td');
      tdCat.appendChild(el('span', 'badge', v.category || '—'));
      tr.appendChild(tdCat);
      tr.addEventListener('click', () => selectVoice(v));
      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    box.appendChild(table);
  }

  function selectVoice(v) {
    state.voiceSelected = v.id;
    setVoiceStatus('');
    $$('#voice-table tr.voice-row').forEach((tr) => {
      tr.classList.toggle('active', tr.dataset.id === v.id);
    });
    syncVoiceSide();
    // 单列布局时试听面板在列表下方：选中后带过去，省得用户还以为没反应。
    if (window.innerWidth <= 980) {
      const btn = $('#voice-play');
      if (btn) btn.scrollIntoView({ behavior: 'smooth', block: 'center' });
    }
  }

  function syncVoiceSide() {
    const v = (state.voices || []).find((x) => x.id === state.voiceSelected);
    const play = $('#voice-play');
    if (!v) {
      $('#voice-selected-name').textContent = '未选择音色';
      $('#voice-selected-id').textContent = '—';
      $('#voice-cat').hidden = true;
      $('#voice-copy-row').hidden = true;
      play.disabled = true;
      return;
    }
    $('#voice-selected-name').textContent = v.name || '—';
    $('#voice-selected-id').textContent = v.id;
    const cat = $('#voice-cat');
    cat.textContent = v.category || '';
    cat.hidden = !v.category;
    $('#voice-copy-id').textContent = v.id;
    $('#voice-copy-row').hidden = false;
    play.disabled = false;
  }

  // 试听状态行：合成结果与播放进度都要可见。
  // 2026-11-30 的线上故障是"接口 200、页面无声"，只 toast 一次不足以定位，
  // 所以把「合成成功 / 播放中 / 被拦截 / 解码失败」都写在播放器下面。
  function setVoiceStatus(text, isErr) {
    const box = $('#voice-status');
    if (!box) return;
    if (!text) {
      box.hidden = true;
      box.textContent = '';
      box.classList.remove('err-text');
      return;
    }
    box.hidden = false;
    box.textContent = text;
    box.classList.toggle('err-text', !!isErr);
  }

  async function playVoice() {
    if (!state.voiceSelected) return;
    const text = $('#voice-text').value.trim() || '你好，这是音色试听。';
    const btn = $('#voice-play');
    const audio = $('#voice-audio');
    btn.disabled = true;
    btn.textContent = '合成中…';
    setVoiceStatus('');
    try {
      const res = await fetch('/panel/api/voices/preview', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', Authorization: 'Bearer ' + state.key },
        body: JSON.stringify({ voice: state.voiceSelected, text }),
      });
      if (!res.ok) {
        let msg = 'HTTP ' + res.status;
        try {
          const j = await res.json();
          msg = (j.error && (j.error.message || j.error.code)) || msg;
        } catch { /* 非 JSON 错误体 */ }
        if (res.status === 401) { showGate(); return; }
        throw new Error(msg);
      }
      const blob = await res.blob();
      if (state.voiceURL) URL.revokeObjectURL(state.voiceURL);
      state.voiceURL = URL.createObjectURL(blob);
      audio.hidden = false;
      audio.onloadedmetadata = () => {
        if (Number.isFinite(audio.duration)) {
          setVoiceStatus(`已合成 ${audio.duration.toFixed(1)}s（${Math.round(blob.size / 1024)}KB）`);
        }
      };
      audio.onplay = () => setVoiceStatus('播放中…');
      audio.onended = () => setVoiceStatus('播放结束');
      audio.onerror = () => setVoiceStatus('音频无法播放：浏览器不支持该编码或媒体被安全策略拦截', true);
      audio.src = state.voiceURL;
      try {
        await audio.play();
      } catch {
        // 不是错误：可能是自动播放策略，控件已显示，让用户手动点。
        setVoiceStatus('已合成，浏览器拦截了自动播放，请点播放器上的播放键');
      }
    } catch (err) {
      setVoiceStatus('合成失败：' + err.message, true);
      toast(err.message, true);
    } finally {
      btn.disabled = false;
      btn.textContent = '合成并播放';
    }
  }

  $('#refresh-api').addEventListener('click', () => loadApiDocs(true));
  $('#api-search').addEventListener('input', () => {
    const list = filteredApi();
    if (!list.some((e) => e.id === state.apiSelected)) {
      state.apiSelected = list.length ? list[0].id : '';
      renderApiDetail();
    }
    renderApiNav();
  });
  $('#refresh-voices').addEventListener('click', () => loadVoices(true));
  $('#voice-search').addEventListener('input', renderVoiceTable);
  $('#voice-play').addEventListener('click', playVoice);
  $('#voice-copy').addEventListener('click', () => copyText($('#voice-copy-id').textContent));

  // ---------- 启动 ----------

  (async function boot() {
    if (!state.key) {
      showGate();
      return;
    }
    try {
      await api('/panel/api/overview');
      showShell();
    } catch {
      localStorage.removeItem(KEY_STORE);
      state.key = '';
      showGate();
    }
  })();
})();
