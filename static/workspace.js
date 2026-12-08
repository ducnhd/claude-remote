// Workspace: several agent sessions at once, each optionally in its own git
// worktree; their live state (working / needs you / done), plan usage, push
// notifications, reviewing and shipping changes, and scheduled automations.
// app.js owns the terminal; this file calls window.CR.openSession().
(function () {
  'use strict';
  const CR = window.CR;
  if (!CR) return;
  const $ = (id) => document.getElementById(id);
  const esc = CR.escapeHtml;

  let sessions = [];
  let agents = ['claude'];
  let prevScreen = 'screen-picker';

  function activeScreen() {
    const el = document.querySelector('.screen.active');
    return el ? el.id : 'screen-picker';
  }
  function go(id) {
    const cur = activeScreen();
    if (cur !== id) prevScreen = cur;
    CR.showScreen(id);
  }

  async function api(path, body) {
    const opts = body === undefined ? {} : {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
    };
    const res = await fetch(path, opts);
    const ct = res.headers.get('Content-Type') || '';
    const data = ct.includes('json') ? await res.json() : await res.text();
    if (!res.ok) throw new Error((data && data.error) || res.status);
    return data;
  }

  const STATE = {
    working: { icon: '●', label: 'working', cls: 'st-working' },
    waiting: { icon: '●', label: 'needs you', cls: 'st-waiting' },
    done: { icon: '●', label: 'done', cls: 'st-done' },
    idle: { icon: '○', label: 'idle', cls: 'st-idle' },
    exited: { icon: '○', label: 'stopped', cls: 'st-exited' },
  };

  function ago(ts) {
    const s = Math.max(0, (Date.now() - new Date(ts).getTime()) / 1000);
    if (s < 60) return 'now';
    if (s < 3600) return Math.floor(s / 60) + 'm';
    if (s < 86400) return Math.floor(s / 3600) + 'h';
    return Math.floor(s / 86400) + 'd';
  }
  function shortDir(p) {
    const parts = (p || '').split('/').filter(Boolean);
    return parts.slice(-2).join('/');
  }

  // --- Live list over Server-Sent Events ---
  function renderSessions() {
    const waiting = sessions.filter((s) => s.state === 'waiting').length;
    const badge = $('sessions-badge');
    badge.textContent = waiting || (sessions.length > 1 ? sessions.length : '');
    badge.classList.toggle('hidden', !waiting && sessions.length <= 1);
    badge.classList.toggle('alert', waiting > 0);

    const list = $('sessions-list');
    if (!sessions.length) {
      list.innerHTML = '<div class="history-empty">No sessions yet. Start one with ＋ New session.</div>';
      return;
    }
    const cur = CR.currentSession();
    list.innerHTML = sessions.map((s) => {
      const st = STATE[s.state] || STATE.idle;
      return '<div class="ws-item' + (s.id === cur ? ' current' : '') + '" data-id="' + esc(s.id) + '">' +
        '<div class="ws-item-main">' +
          '<div class="ws-item-title"><span class="st ' + st.cls + '">' + st.icon + '</span> ' + esc(s.name) + '</div>' +
          '<div class="ws-item-meta"><span class="' + st.cls + '-text">' + st.label + '</span> · ' + esc(s.agent) +
            (s.branch ? ' · <span class="ws-branch">' + esc(s.branch) + '</span>' : '') +
            ' · ' + ago(s.created) + ' · ' + esc(shortDir(s.dir)) + '</div>' +
          (s.message ? '<div class="ws-item-msg">' + esc(s.message) + '</div>' : '') +
        '</div>' +
        '<div class="ws-item-acts">' +
          '<button type="button" data-act="changes" title="Changes">±</button>' +
          (s.id === 'main' ? '' : '<button type="button" data-act="remove" title="Stop and remove">✕</button>') +
        '</div></div>';
    }).join('');
  }

  $('sessions-list').addEventListener('click', async (e) => {
    const item = e.target.closest('.ws-item');
    if (!item) return;
    const s = sessions.find((x) => x.id === item.dataset.id);
    if (!s) return;
    const act = e.target.dataset.act;
    if (act === 'changes') { openChanges(s.id); return; }
    if (act === 'remove') {
      const wt = s.worktree && confirm('Also delete its worktree folder?\n\nThe branch ' + s.branch + ' is kept either way.\nCancel keeps the folder.');
      if (!wt && !confirm('Stop and remove "' + s.name + '"?')) return;
      try { await api('/api/live/stop', { id: s.id, remove: true, delete_worktree: wt }); } catch (err) { alert(err.message); }
      return;
    }
    CR.openSession(s.id, s.name + ' · ' + shortDir(s.dir));
  });

  let events = null;
  function listen() {
    if (events) events.close();
    events = new EventSource('/api/live/events');
    events.onmessage = (e) => {
      try {
        const next = JSON.parse(e.data);
        notifyInPage(sessions, next);
        sessions = next;
        renderSessions();
      } catch (err) {}
    };
    events.onerror = () => {
      // EventSource retries by itself; after a long outage, start over.
      if (events.readyState === EventSource.CLOSED) setTimeout(listen, 5000);
    };
  }

  // While the page is open, a session needing you is shown even without
  // push: a short banner on the chat of another session.
  function notifyInPage(before, after) {
    const cur = CR.currentSession();
    for (const s of after) {
      const old = before.find((x) => x.id === s.id);
      if (!old || old.state === s.state || s.id === cur) continue;
      if (s.state === 'waiting' || s.state === 'done') {
        toast((s.state === 'waiting' ? '⏳ ' + s.name + ' needs you' : '✅ ' + s.name + ' finished'), s);
      }
    }
  }
  let toastEl = null;
  function toast(text, s) {
    if (!toastEl) {
      toastEl = document.createElement('div');
      toastEl.id = 'ws-toast';
      document.body.appendChild(toastEl);
    }
    toastEl.textContent = text;
    toastEl.onclick = () => {
      toastEl.classList.remove('show');
      if (s) CR.openSession(s.id, s.name + ' · ' + shortDir(s.dir));
    };
    toastEl.classList.add('show');
    clearTimeout(toastEl._t);
    toastEl._t = setTimeout(() => toastEl.classList.remove('show'), 6000);
  }

  async function loadUsage() {
    try {
      const u = await api('/api/usage');
      const rl = u.rate_limits || {};
      const now = Date.now() / 1000;
      const part = (w, label) => (w && w.used_percentage != null && (!w.resets_at || w.resets_at > now))
        ? label + ' ' + Math.round(w.used_percentage) + '%' : '';
      const text = [part(rl.five_hour, '5h'), part(rl.seven_day, 'wk')].filter(Boolean).join(' · ');
      const pill = $('usage-pill');
      pill.textContent = text;
      pill.title = 'Claude plan usage' + (rl.five_hour && rl.five_hour.resets_at
        ? ' · 5h window resets ' + new Date(rl.five_hour.resets_at * 1000).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : '');
      pill.classList.toggle('hidden', !text);
    } catch (e) {}
  }

  $('btn-sessions').addEventListener('click', () => {
    if (activeScreen() === 'screen-sessions') { CR.showScreen(prevScreen); return; }
    go('screen-sessions');
    loadUsage();
    renderSessions();
  });
  $('btn-sessions-back').addEventListener('click', () => CR.showScreen(prevScreen === 'screen-sessions' ? 'screen-picker' : prevScreen));

  // --- New session ---
  function recentDirs() {
    try { return JSON.parse(localStorage.getItem('ws-dirs') || '[]'); } catch (e) { return []; }
  }
  function rememberDir(d) {
    const list = [d, ...recentDirs().filter((x) => x !== d)].slice(0, 8);
    try { localStorage.setItem('ws-dirs', JSON.stringify(list)); } catch (e) {}
  }
  function fillAgents(sel) {
    sel.innerHTML = agents.map((a) => '<option>' + esc(a) + '</option>').join('');
  }
  function fillDirs() {
    // Worktrees are made per session: suggest the projects, not them.
    const dirs = [...new Set([CR.selectedDir(), ...recentDirs(), ...sessions.filter((s) => !s.worktree).map((s) => s.dir)].filter(Boolean))];
    $('dir-suggestions').innerHTML = dirs.map((d) => '<option value="' + esc(d) + '">').join('');
    return dirs[0] || '';
  }
  async function loadAgents() {
    try { agents = (await api('/api/live')).agents || agents; } catch (e) {}
  }

  $('btn-new-session').addEventListener('click', async () => {
    await loadAgents();
    fillAgents($('new-agent'));
    const d = fillDirs();
    if (!$('new-dir').value) $('new-dir').value = d;
    $('new-error').textContent = '';
    go('screen-new');
  });
  $('btn-new-back').addEventListener('click', () => go('screen-sessions'));
  $('new-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    const btn = e.target.querySelector('button[type=submit]');
    btn.disabled = true;
    $('new-error').textContent = '';
    try {
      const s = await api('/api/live/start', {
        agent: $('new-agent').value, dir: $('new-dir').value.trim(), name: $('new-name').value,
        prompt: $('new-prompt').value, worktree: $('new-worktree').checked,
      });
      rememberDir($('new-dir').value.trim());
      $('new-name').value = '';
      $('new-prompt').value = '';
      CR.openSession(s.id, s.name + ' · ' + shortDir(s.dir));
    } catch (err) {
      $('new-error').textContent = err.message;
    } finally {
      btn.disabled = false;
    }
  });

  // --- Changes: review, commit, push, PR ---
  let changesId = 'main';
  async function openChanges(id) {
    changesId = id || CR.currentSession();
    const s = sessions.find((x) => x.id === changesId);
    $('changes-title').textContent = s ? s.name : 'Changes';
    $('changes-result').textContent = '';
    go('screen-changes');
    loadChanges();
  }
  async function loadChanges() {
    const box = $('changes-files');
    box.innerHTML = '<div class="history-empty">Loading…</div>';
    try {
      const st = await api('/api/git/status?id=' + encodeURIComponent(changesId));
      if (!st.git) { box.innerHTML = '<div class="history-empty">Not a git repository.</div>'; return; }
      const head = '<div class="ws-git-head">⎇ ' + esc(st.branch || '(detached)') +
        (st.upstream ? ' → ' + esc(st.upstream) + (st.ahead ? ' · ↑' + st.ahead : '') + (st.behind ? ' · ↓' + st.behind : '') : ' · not pushed yet') + '</div>';
      $('btn-open-pr').classList.toggle('hidden', !st.gh);
      if (!st.files.length) {
        box.innerHTML = head + '<div class="history-empty">No uncommitted changes.</div>';
        return;
      }
      box.innerHTML = head + st.files.map((f) =>
        '<div class="ws-file" data-path="' + esc(f.path) + '">' +
          '<span class="ws-fstat">' + esc(f.status.trim() || 'M') + '</span>' +
          '<span class="ws-fpath">' + esc(f.path) + '</span>' +
          '<span class="ws-add">+' + f.added + '</span><span class="ws-del">−' + f.deleted + '</span>' +
        '</div>').join('');
    } catch (e) {
      box.innerHTML = '<div class="history-empty">' + esc(e.message) + '</div>';
    }
  }
  $('changes-files').addEventListener('click', async (e) => {
    const f = e.target.closest('.ws-file');
    if (!f) return;
    $('diff-title').textContent = f.dataset.path;
    $('diff-text').innerHTML = 'Loading…';
    go('screen-diff');
    try {
      const text = await api('/api/git/diff?id=' + encodeURIComponent(changesId) + '&path=' + encodeURIComponent(f.dataset.path));
      $('diff-text').innerHTML = String(text).split('\n').map((l) => {
        const cls = l.startsWith('+') && !l.startsWith('+++') ? 'd-add'
          : l.startsWith('-') && !l.startsWith('---') ? 'd-del' : l.startsWith('@@') ? 'd-hunk' : '';
        return '<span class="' + cls + '">' + esc(l) + '</span>';
      }).join('\n');
    } catch (err) {
      $('diff-text').textContent = err.message;
    }
  });
  $('btn-diff-back').addEventListener('click', () => go('screen-changes'));
  $('btn-changes-back').addEventListener('click', () => CR.showScreen(prevScreen === 'screen-diff' ? 'screen-sessions' : prevScreen));
  $('btn-changes-refresh').addEventListener('click', loadChanges);
  $('btn-changes').addEventListener('click', () => openChanges(CR.currentSession()));

  function result(html, ok) {
    const el = $('changes-result');
    el.innerHTML = html;
    el.className = 'ws-result ' + (ok ? 'ok' : 'err');
  }
  async function busy(btn, fn) {
    const label = btn.textContent;
    btn.disabled = true;
    btn.textContent = '…';
    try { await fn(); } catch (e) { result(esc(e.message), false); } finally { btn.disabled = false; btn.textContent = label; }
  }
  $('btn-draft-msg').addEventListener('click', (e) => busy(e.target, async () => {
    result('Asking Claude for a message…', true);
    const r = await api('/api/git/message', { id: changesId });
    $('commit-msg').value = r.message;
    result('', true);
  }));
  async function commit(push) {
    const message = $('commit-msg').value.trim();
    if (!message) { result('Write a commit message, or tap ✨ Draft.', false); return; }
    let r;
    try {
      r = await api('/api/git/commit', { id: changesId, message, push });
    } catch (e) {
      // The server refuses to push to the default branch unasked.
      if (!push || !/default branch/.test(e.message) || !confirm(e.message + '\n\nCommit and push there anyway?')) throw e;
      r = await api('/api/git/commit', { id: changesId, message, push, allow_default: true });
    }
    $('commit-msg').value = '';
    let html = 'Committed ' + esc(r.commit);
    if (push) html += r.pushed ? ' and pushed.' : ' — push failed: ' + esc(r.push_error || '');
    result(html, !push || r.pushed);
    loadChanges();
  }
  $('btn-commit').addEventListener('click', (e) => busy(e.target, () => commit(false)));
  $('btn-commit-push').addEventListener('click', (e) => busy(e.target, () => commit(true)));
  $('btn-open-pr').addEventListener('click', (e) => busy(e.target, async () => {
    const r = await api('/api/git/pr', { id: changesId, draft: $('pr-draft').checked });
    result((r.existing ? 'A PR already exists: ' : 'Opened ') + '<a href="' + esc(r.url) + '" target="_blank" rel="noopener">' + esc(r.url) + '</a>', true);
    loadChanges();
  }));

  // --- Automations ---
  const DAYS = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
  function when(a) {
    if (a.every === 'hour') return 'every hour';
    return (a.every === 'week' ? 'every ' + DAYS[a.weekday] : 'daily') + ' at ' + a.time;
  }
  async function loadAutomations() {
    const box = $('auto-list');
    try {
      const list = (await api('/api/automations')).automations;
      box.innerHTML = list.length ? list.map((a) =>
        '<div class="ws-item" data-id="' + esc(a.id) + '">' +
          '<div class="ws-item-main">' +
            '<div class="ws-item-title">' + (a.enabled ? '⏰ ' : '⏸ ') + esc(a.name) + '</div>' +
            '<div class="ws-item-meta">' + esc(when(a)) + ' · ' + esc(a.agent) + ' · ' + esc(shortDir(a.dir)) +
              (a.enabled && a.next_run ? ' · next ' + new Date(a.next_run).toLocaleString([], { weekday: 'short', hour: '2-digit', minute: '2-digit' }) : '') + '</div>' +
            (a.last_error ? '<div class="ws-item-msg ws-error">' + esc(a.last_error) + '</div>' : '') +
          '</div>' +
          '<div class="ws-item-acts">' +
            '<button type="button" data-act="run" title="Run now">▶</button>' +
            '<button type="button" data-act="toggle" title="Pause / resume">' + (a.enabled ? '⏸' : '⏵') + '</button>' +
            '<button type="button" data-act="delete" title="Delete">✕</button>' +
          '</div></div>').join('')
        : '<div class="history-empty">No automations yet.</div>';
      box._list = list;
    } catch (e) {
      box.innerHTML = '<div class="history-empty">' + esc(e.message) + '</div>';
    }
  }
  $('auto-list').addEventListener('click', async (e) => {
    const item = e.target.closest('.ws-item');
    const act = e.target.dataset.act;
    if (!item || !act) return;
    const a = ($('auto-list')._list || []).find((x) => x.id === item.dataset.id);
    try {
      if (act === 'run') { await api('/api/automations', { action: 'run', id: a.id }); toast('▶ ' + a.name + ' started', null); }
      if (act === 'toggle') await api('/api/automations', Object.assign({}, a, { enabled: !a.enabled }));
      if (act === 'delete' && confirm('Delete "' + a.name + '"?')) await api('/api/automations', { action: 'delete', id: a.id });
    } catch (err) { alert(err.message); }
    loadAutomations();
  });
  $('btn-automations').addEventListener('click', async () => {
    await loadAgents();
    fillAgents($('auto-agent'));
    const d = fillDirs();
    if (!$('auto-dir').value) $('auto-dir').value = d;
    go('screen-automations');
    loadAutomations();
  });
  $('btn-auto-back').addEventListener('click', () => go('screen-sessions'));
  $('auto-every').addEventListener('change', () => {
    const v = $('auto-every').value;
    $('auto-weekday-wrap').classList.toggle('hidden', v !== 'week');
    $('auto-time-wrap').classList.toggle('hidden', v === 'hour');
  });
  $('auto-form').addEventListener('submit', async (e) => {
    e.preventDefault();
    $('auto-error').textContent = '';
    try {
      await api('/api/automations', {
        name: $('auto-name').value, agent: $('auto-agent').value, dir: $('auto-dir').value.trim(),
        prompt: $('auto-prompt').value, every: $('auto-every').value, time: $('auto-time').value,
        weekday: parseInt($('auto-weekday').value, 10), worktree: $('auto-worktree').checked, enabled: true,
      });
      rememberDir($('auto-dir').value.trim());
      $('auto-name').value = '';
      $('auto-prompt').value = '';
      loadAutomations();
    } catch (err) {
      $('auto-error').textContent = err.message;
    }
  });

  // --- Push notifications ---
  // iPhone only delivers web push to a page added to the Home Screen.
  const standalone = window.navigator.standalone || matchMedia('(display-mode: standalone)').matches;
  function b64ToBytes(b64) {
    const pad = '='.repeat((4 - (b64.length % 4)) % 4);
    const raw = atob((b64 + pad).replace(/-/g, '+').replace(/_/g, '/'));
    return Uint8Array.from(raw, (c) => c.charCodeAt(0));
  }
  async function pushState() {
    if (!('serviceWorker' in navigator) || !('PushManager' in window)) return 'unsupported';
    const reg = await navigator.serviceWorker.getRegistration();
    const sub = reg && await reg.pushManager.getSubscription();
    return sub ? 'on' : 'off';
  }
  async function showPushState() {
    const st = await pushState().catch(() => 'unsupported');
    $('btn-notify').textContent = st === 'on' ? '🔔 Notifications on' : '🔔 Notify me';
    $('btn-notify').dataset.state = st;
  }
  $('btn-notify').addEventListener('click', async () => {
    const st = $('btn-notify').dataset.state;
    if (st === 'unsupported') {
      alert(standalone ? 'This browser cannot receive push notifications.'
        : 'On iPhone: tap Share → Add to Home Screen, open Claude Remote from the Home Screen, then tap 🔔 again.');
      return;
    }
    try {
      if (st === 'on') {
        if (!confirm('Send a test notification? (Cancel turns notifications off.)')) {
          const reg = await navigator.serviceWorker.getRegistration();
          const sub = reg && await reg.pushManager.getSubscription();
          if (sub) { await api('/api/push/unsubscribe', { endpoint: sub.endpoint }); await sub.unsubscribe(); }
        } else {
          await api('/api/push/test', {});
        }
        showPushState();
        return;
      }
      const perm = await Notification.requestPermission();
      if (perm !== 'granted') { alert('Notifications are blocked for this site.'); return; }
      const reg = await navigator.serviceWorker.register('/sw.js');
      await navigator.serviceWorker.ready;
      const { key } = await api('/api/push/key');
      const sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: b64ToBytes(key) });
      await api('/api/push/subscribe', sub.toJSON());
      await api('/api/push/test', {});
      showPushState();
    } catch (err) {
      alert('Could not turn on notifications: ' + err.message);
    }
  });
  if ('serviceWorker' in navigator) navigator.serviceWorker.register('/sw.js').catch(() => {});

  document.addEventListener('cr:session', renderSessions);
  listen();
  loadAgents();
  showPushState();
})();
