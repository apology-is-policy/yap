// Yap's chat explorer: the display theme, local times, the live stream, a
// window of messages that grows upwards as you scroll, unread counts in the
// side pane, and posting without leaving the page. Every page works without
// this script; it only makes them better.
(() => {
  'use strict';
  const root = document.documentElement;
  root.classList.add('js');

  const saved = {
    get(k) { try { return localStorage.getItem(k); } catch { return null; } },
    set(k, v) { try { localStorage.setItem(k, v); } catch { /* private mode */ } },
  };

  // The theme is set before the page is drawn, so it never flashes.
  const THEME_LIST = [
    { id: 'carbon',   short: 'Carbon',   name: 'Carbon Optics',     tag: 'High contrast · pale champagne',   group: 'DARK FIELD' },
    { id: 'signal',   short: 'Signal',   name: 'Signal Amber',      tag: 'Graphite · industrial amber',      group: 'DARK FIELD' },
    { id: 'abyssal',  short: 'Abyssal',  name: 'Abyssal Sonar',     tag: 'Blue-black · sea glass',           group: 'DARK FIELD' },
    { id: 'oxide',    short: 'Oxide',    name: 'Oxidized Archive',  tag: 'Iron-black · verdigris',           group: 'DARK FIELD' },
    { id: 'combine',  short: 'Combine',  name: 'Combine Relay',     tag: 'Occupation steel · cold relay',    group: 'TERMINAL STUDIES' },
    { id: 'deusex',   short: 'Deus Ex',  name: 'Deus Ex Access',    tag: 'Midnight blue · aged gold',        group: 'TERMINAL STUDIES' },
    { id: 'shock',    short: 'Shock',    name: 'System Shock Node', tag: 'Machine violet · surgical teal',   group: 'TERMINAL STUDIES' },
    { id: 'sin',      short: 'SiN',      name: 'SiN Network',       tag: 'Petrol black · warning orange',    group: 'TERMINAL STUDIES' },
    { id: 'mesa',     short: 'Mesa',     name: 'Black Mesa Lab',    tag: 'Lab graphite · aged amber',        group: 'TERMINAL STUDIES' },
    { id: 'strogg',   short: 'Strogg',   name: 'Strogg Process',    tag: 'Black iron · dried oxide',         group: 'TERMINAL STUDIES' },
    { id: 'genera',   short: 'Ivory',    name: 'Genera Ivory',      tag: 'Cool ivory · ink blue',            group: 'LIGHT FIELD' },
    { id: 'mineral',  short: 'Mineral',  name: 'Mineral Sage',      tag: 'Gray green · deep teal',           group: 'LIGHT FIELD' },
    { id: 'logic',    short: 'Logic',    name: 'Warm Logic',        tag: 'Putty paper · aubergine',          group: 'LIGHT FIELD' },
    { id: 'daylight', short: 'Daylight', name: 'Daylight',          tag: 'Warm parchment · signal ember',    group: 'HALCYON LEGACY' },
    { id: 'nightjar', short: 'Nightjar', name: 'Nightjar',          tag: 'Dusk charcoal · bonfire ember',    group: 'HALCYON LEGACY' },
  ];
  const THEMES = Object.fromEntries(THEME_LIST.map((t) => [t.id, t]));
  const resolveTheme = (id) => {
    if (id === 'ivory') return 'genera';
    return THEMES[id] ? id : 'carbon';
  };
  let theme = resolveTheme(saved.get('yap-theme'));
  root.dataset.theme = theme;

  // The most messages a page keeps; it drops the far end beyond that.
  const CAP = 400;

  document.addEventListener('DOMContentLoaded', () => {
    const $ = (id) => document.getElementById(id);
    const pad = (n) => String(n).padStart(2, '0');

    // ── Theme picker (cached in localStorage, synced across tabs) ──────
    const themeBtn = $('theme');
    const themeMenu = $('thememenu');
    const esc = (s) => s.replace(/[&<>"]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' }[c]));
    const showTheme = () => {
      const cur = THEMES[theme];
      if (themeBtn) themeBtn.querySelector('.lbl').textContent = cur.short;
      if ($('themename')) $('themename').textContent = cur.name;
      if (themeMenu) {
        for (const opt of themeMenu.querySelectorAll('.tm-opt')) {
          opt.setAttribute('aria-checked', String(opt.dataset.themeId === theme));
        }
      }
    };
    const setThemeMenu = (open) => {
      if (!themeMenu) return;
      themeMenu.hidden = !open;
      themeBtn?.setAttribute('aria-expanded', String(open));
    };
    if (themeMenu) {
      let html = `<div class="tm-hd"><span>Display Theme</span><span>${THEME_LIST.length}</span></div>`;
      let lastGroup = '';
      for (const t of THEME_LIST) {
        if (t.group !== lastGroup) {
          lastGroup = t.group;
          html += `<div class="tm-grp">${esc(t.group)}</div>`;
        }
        html += `<button type="button" class="tm-opt" role="menuitemradio" aria-checked="${t.id === theme}" data-theme-id="${t.id}">` +
          `<span class="tpv" data-pv="${t.id}" aria-hidden="true"><i></i><i></i><i></i></span>` +
          `<span class="tm-copy"><strong>${esc(t.name)}</strong><small>${esc(t.tag)}</small></span>` +
          `<b aria-hidden="true">✓</b></button>`;
      }
      themeMenu.innerHTML = html;
      themeMenu.addEventListener('click', (e) => {
        const btn = e.target.closest('.tm-opt');
        if (!btn) return;
        theme = resolveTheme(btn.dataset.themeId);
        root.dataset.theme = theme;
        saved.set('yap-theme', theme);
        showTheme();
        setThemeMenu(false);
        themeBtn?.focus();
      });
    }
    showTheme();
    themeBtn?.addEventListener('click', (e) => {
      e.stopPropagation();
      setThemeMenu(themeMenu ? themeMenu.hidden : false);
    });
    document.addEventListener('click', (e) => {
      if (themeMenu && !themeMenu.hidden && !e.target.closest('#thememenu, #theme')) setThemeMenu(false);
    });
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && themeMenu && !themeMenu.hidden) {
        setThemeMenu(false);
        themeBtn?.focus();
      }
    });
    window.addEventListener('storage', (e) => {
      if (e.key === 'yap-theme') {
        theme = resolveTheme(e.newValue);
        root.dataset.theme = theme;
        showTheme();
      } else if (e.key === 'yap-alerts') {
        showAlertsState();
      }
    });

    // ── Desktop alerts & tab-title mention badge ───────────────────────
    const baseTitle = document.title;
    const alertsBtn = $('alerts');
    const alertsEnabled = () =>
      saved.get('yap-alerts') === '1' && 'Notification' in window && Notification.permission === 'granted';
    const showAlertsState = () => {
      if (!alertsBtn) return;
      const supported = 'Notification' in window;
      const denied = supported && Notification.permission === 'denied';
      const on = alertsEnabled();
      alertsBtn.classList.toggle('on', on);
      alertsBtn.classList.toggle('denied', denied);
      alertsBtn.setAttribute('aria-pressed', String(on));
      if (!supported) {
        alertsBtn.title = 'Desktop notifications are not supported in this browser';
      } else if (denied) {
        alertsBtn.title = 'Desktop notifications are blocked in browser site settings';
      } else if (on) {
        alertsBtn.title = 'Desktop notifications ON for @mentions, replies, and direct messages';
      } else {
        alertsBtn.title = 'Enable desktop notifications for @mentions, replies, and direct messages';
      }
    };
    showAlertsState();
    alertsBtn?.addEventListener('click', async () => {
      if (!('Notification' in window)) return;
      if (alertsEnabled()) {
        saved.set('yap-alerts', '0');
        showAlertsState();
        return;
      }
      if (Notification.permission === 'default') {
        try { await Notification.requestPermission(); } catch { /* ignore */ }
      }
      if (Notification.permission === 'granted') {
        saved.set('yap-alerts', '1');
      }
      showAlertsState();
    });

    // A new DM can arrive before the conversation exists in this sidebar.
    let unlistedNotices = 0;
    const updateTitleBadge = () => {
      let total = unlistedNotices;
      for (const el of document.querySelectorAll('.side .item .at')) {
        const n = parseInt(el.textContent.replace(/^@/, ''), 10);
        if (!isNaN(n) && n > 0) total += n;
      }
      document.title = total > 0 ? `(@${total}) ${baseTitle}` : baseTitle;
    };
    updateTitleBadge();

    // ── Times elsewhere, in the viewer's own zone ──────────────────────
    // In the server's style: 15:04 today, 12-15 15:04 this year, the full
    // date before that. Messages get theirs from decorate, below.
    const localTime = (d) => {
      const now = new Date();
      const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
      if (d.toDateString() === now.toDateString()) return hm;
      const md = `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hm}`;
      return d.getFullYear() === now.getFullYear() ? md : `${d.getFullYear()}-${md}`;
    };
    const localizeTimes = (scope = document) => {
      for (const t of scope.querySelectorAll('time[datetime]')) {
        const d = new Date(t.getAttribute('datetime'));
        if (t.closest('#msgs, #tmsgs') || isNaN(d)) continue;
        t.textContent = localTime(d);
        t.title = d.toLocaleString();
      }
    };
    localizeTimes();

    // ── Quick '/' shortcut to jump to or focus Search ──────────────────
    document.addEventListener('keydown', (e) => {
      if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) return;
      const el = document.activeElement;
      if (el && (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA' || el.tagName === 'SELECT' || el.isContentEditable)) return;
      e.preventDefault();
      const qi = $('qinput');
      if (qi) { qi.focus(); qi.select(); }
      else location.href = '/search';
    });

    // ── Side pane on narrow screens ────────────────────────────────────
    const sideBtn = $('sidebtn');
    const side = (open) => {
      document.body.classList.toggle('side-open', open);
      sideBtn?.setAttribute('aria-expanded', String(open));
    };
    sideBtn?.addEventListener('click', () => side(!document.body.classList.contains('side-open')));
    document.addEventListener('keydown', (e) => { if (e.key === 'Escape') side(false); });
    document.addEventListener('click', (e) => {
      if (document.body.classList.contains('side-open') && !e.target.closest('#side, #sidebtn')) side(false);
    });

    // ── Unread counts, kept in this browser ────────────────────────────
    const readSeen = () => { try { return JSON.parse(saved.get('yap-seen') || '{}') || {}; } catch { return {}; } };
    const seen = readSeen();
    const saveSeen = () => {
      // Another tab may have seen more; keep the larger of each.
      const other = readSeen();
      for (const [k, v] of Object.entries(other)) if (!(v <= seen[k])) seen[k] = v;
      saved.set('yap-seen', JSON.stringify(seen));
    };
    const badge = (a) => {
      const conv = a.dataset.conv;
      const seq = Number(a.dataset.seq) || 0;
      // A conversation seen for the first time counts from now.
      if (!(conv in seen)) seen[conv] = seq;
      const n = seq - seen[conv];
      a.querySelector('.un').textContent = n > 0 ? (n > 99 ? '99+' : String(n)) : '';
      a.classList.toggle('unread', n > 0);
    };
    const items = () => document.querySelectorAll('.side .item[data-conv]');
    items().forEach(badge);
    saveSeen();

    // ── The conversation ───────────────────────────────────────────────
    const box = $('msgs');
    const scroller = $('scroll');
    const conv = box?.dataset.conv;
    const jump = $('jump');
    let older = Number(box?.dataset.older) || 0; // the message before which to load; 0 when there is no more
    let atLatest = box?.dataset.historical !== '1'; // the page holds the newest message
    let pending = 0; // new messages not yet shown
    let stick = false; // scroll to the next message, the viewer's own

    const msgs = () => box.querySelectorAll('.msg');
    const nearBottom = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 80;

    const dayLabel = (d) => {
      const today = new Date();
      const yesterday = new Date(today.getFullYear(), today.getMonth(), today.getDate() - 1);
      if (d.toDateString() === today.toDateString()) return 'Today';
      if (d.toDateString() === yesterday.toDateString()) return 'Yesterday';
      const o = { weekday: 'short', day: 'numeric', month: 'short' };
      if (d.getFullYear() !== today.getFullYear()) o.year = 'numeric';
      return d.toLocaleDateString(undefined, o);
    };
    const dateOf = (m) => new Date(m.querySelector('time')?.getAttribute('datetime') || NaN);

    // A reply quotes the start of the message it answers; a quote longer
    // than its first lines gets … to open it.
    const quotes = (scope = box) => {
      if (!scope) return;
      const fresh = [...scope.querySelectorAll('.quote:not([data-q])')];
      const long = fresh.map((q) => {
        const b = q.querySelector('.qb');
        return b.scrollHeight > b.clientHeight + 2;
      });
      fresh.forEach((q, i) => {
        q.dataset.q = '1';
        if (!long[i]) return;
        q.classList.add('long');
        q.querySelector('.qmore').hidden = false;
      });
    };

    const localizeMsgTimes = (scope) => {
      if (!scope) return;
      for (const m of scope.querySelectorAll('.msg')) {
        const d = dateOf(m);
        if (isNaN(d)) continue;
        const t = m.querySelector('time');
        if (t && !t.dataset.local) {
          t.textContent = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
          t.title = d.toLocaleString();
          t.dataset.local = '1';
        }
      }
    };

    // Times in the viewer's own zone, and a divider where the day changes.
    const decorate = () => {
      box.querySelectorAll('.day').forEach((x) => x.remove());
      let last = '';
      for (const m of msgs()) {
        const d = dateOf(m);
        if (isNaN(d)) continue;
        const t = m.querySelector('time');
        if (!t.dataset.local) {
          t.textContent = `${pad(d.getHours())}:${pad(d.getMinutes())}`;
          t.title = d.toLocaleString();
          t.dataset.local = '1';
        }
        if (d.toDateString() !== last) {
          const sep = document.createElement('div');
          sep.className = 'day';
          sep.textContent = dayLabel(d);
          m.before(sep);
          last = d.toDateString();
        }
      }
      quotes();
    };

    // keep runs fn, which changes the list, and keeps the message the viewer
    // is reading where it was.
    const keep = (fn) => {
      const top = scroller.getBoundingClientRect().top;
      const bottom = nearBottom();
      let anchor = null;
      let off = 0;
      for (const m of msgs()) {
        const r = m.getBoundingClientRect();
        if (r.bottom > top) { anchor = m; off = r.top - top; break; }
      }
      fn();
      if ((bottom || stick) && atLatest) {
        scroller.scrollTop = scroller.scrollHeight;
      } else if (anchor?.isConnected) {
        scroller.scrollTop += anchor.getBoundingClientRect().top - top - off;
      }
    };

    const olderLink = () => $('older');
    const showOlder = () => {
      let a = olderLink();
      if (!older) { a?.remove(); return; }
      if (!a) {
        a = document.createElement('a');
        a.id = 'older';
        a.className = 'older';
        scroller.prepend(a);
      }
      a.href = `?before=${older}`;
      a.textContent = 'Earlier messages';
      a.classList.remove('loading');
    };

    const status = () => {
      const n = msgs().length;
      const stat = $('stat');
      if (stat) stat.textContent = `${n} message${n === 1 ? '' : 's'} shown${older ? '' : ' · from the start'}${atLatest ? '' : ' · not the newest'}`;
      if (!jump) return;
      const show = !atLatest || pending > 0 || !nearBottom();
      jump.hidden = !show;
      jump.textContent = pending > 0 ? `${pending} new ↓` : 'Latest ↓';
    };

    // The viewer has seen the conversation up to the newest message shown.
    const markSeen = () => {
      if (!conv || box.dataset.threadRoot || document.hidden || !atLatest || !nearBottom()) return;
      const last = [...msgs()].pop();
      const seq = Number(last?.dataset.seq) || Number(box.dataset.seq) || 0;
      if (!(seq <= seen[conv])) seen[conv] = seq;
      const a = document.querySelector(`.side .item[data-conv="${conv}"]`);
      if (a && Number(a.dataset.seq) < seq) a.dataset.seq = seq;
      if (a) {
        a.querySelector('.at')?.remove();
        badge(a);
      }
      updateTitleBadge();
      saveSeen();
    };

    let loading = false;
    let hunt = 0; // pages loaded to find the message in the URL
    const loadOlder = async () => {
      if (loading || !older || !conv || box.dataset.threadRoot) return;
      loading = true;
      const a = olderLink();
      if (a) { a.textContent = 'Loading…'; a.classList.add('loading'); }
      try {
        const r = await fetch(`/older?c=${conv}&before=${older}`, { credentials: 'same-origin' });
        if (!r.ok) throw new Error(`HTTP ${r.status}`);
        const more = r.headers.get('X-Yap-More') === '1';
        const t = document.createElement('template');
        t.innerHTML = await r.text();
        const got = [...t.content.querySelectorAll('.msg')];
        keep(() => {
          const first = box.querySelector('.msg');
          for (const m of got) if (!document.getElementById(m.id)) box.insertBefore(m, first);
          older = more && got.length ? Number(got[0].dataset.id) : 0;
          // Too many: drop the newest. The page no longer holds them.
          const all = msgs();
          if (all.length > CAP) {
            for (let i = CAP; i < all.length; i++) all[i].remove();
            atLatest = false;
          }
          decorate();
        });
        showOlder();
      } catch {
        if (a) { a.textContent = 'Could not load earlier messages. Scroll up to try again.'; a.classList.remove('loading'); }
      } finally {
        loading = false;
        status();
      }
      findTarget();
    };

    // A link to a message further back loads pages until it is shown.
    const findTarget = () => {
      const id = location.hash.slice(1);
      if (!/^m\d+$/.test(id)) return;
      const el = document.getElementById(id);
      if (el) {
        el.scrollIntoView({ block: 'center' });
        el.classList.add('flash');
        setTimeout(() => el.classList.remove('flash'), 2000);
        hunt = -1;
      } else if (hunt >= 0 && hunt < 20 && older) {
        hunt++;
        loadOlder();
      }
    };

    // ── Pinned messages bar state (remembered per conversation) ────────
    const pinsBar = $('pinsbar');
    if (pinsBar) {
      const pk = `yap-pins-${pinsBar.dataset.conv}`;
      if (saved.get(pk) === '0') pinsBar.open = false;
      pinsBar.addEventListener('toggle', () => saved.set(pk, pinsBar.open ? '1' : '0'));
    }

    // ── Split-pane Thread Drawer ───────────────────────────────────────
    const convPane = $('convpane');
    const drawer = $('tdrawer');
    let drawerRequest = 0;
    const closeThread = () => {
      drawerRequest++;
      if (!drawer) return;
      drawer.hidden = true;
      drawer.innerHTML = '';
      convPane?.classList.remove('has-thread');
    };
    const wireDrawer = () => {
      const tscroll = $('tscroll');
      const tmsgs = $('tmsgs');
      const tform = $('tcomposer');
      if (!tmsgs) return;
      localizeMsgTimes(tmsgs);
      quotes(tmsgs);
      if (tscroll) tscroll.scrollTop = tscroll.scrollHeight;
      drawer.querySelector('.td-close')?.addEventListener('click', closeThread);
      tmsgs.addEventListener('click', (e) => {
        const qm = e.target.closest('.qmore');
        if (qm) {
          const open = qm.closest('.quote').classList.toggle('open');
          qm.setAttribute('aria-expanded', String(open));
          qm.textContent = open ? 'Less' : '…';
          return;
        }
        const rp = e.target.closest('[data-reply]');
        if (rp && tform) {
          const rt = tform.querySelector('input[name=reply_to]');
          const lbl = tform.querySelector('.tlbl');
          rt.value = rp.dataset.reply;
          if (lbl) lbl.textContent = `Replying to #${rp.dataset.reply} · @${rp.dataset.author}`;
          tform.querySelector('textarea')?.focus();
        }
      });
      if (tform) {
        const ta = tform.querySelector('textarea');
        const rt = tform.querySelector('input[name=reply_to]');
        const lbl = tform.querySelector('.tlbl');
        const rootId = tmsgs.dataset.root;
        const resetDrawerReply = () => {
          const def = rt.dataset.default || rootId;
          rt.value = def;
          if (lbl) lbl.textContent = `Replying in thread #${rootId} (↩ #${def})`;
        };
        ta.addEventListener('keydown', (e) => {
          if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); tform.requestSubmit(); }
          if (e.key === 'Escape') resetDrawerReply();
        });
        tform.addEventListener('submit', async (e) => {
          e.preventDefault();
          if (!ta.value.trim()) return;
          const btn = tform.querySelector('button.primary');
          btn.disabled = true;
          try {
            const r = await fetch(tform.action, {
              method: 'POST',
              body: new URLSearchParams(new FormData(tform)),
              headers: { 'X-Yap-Fetch': '1' },
              credentials: 'same-origin',
            });
            if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
            ta.value = '';
            tform.querySelector('.err')?.remove();
            resetDrawerReply();
          } catch (err) {
            let p = tform.querySelector('.err');
            if (!p) {
              p = document.createElement('p');
              p.className = 'err';
              p.setAttribute('role', 'alert');
              tform.prepend(p);
            }
            p.textContent = err.message;
          } finally {
            btn.disabled = false;
            ta.focus();
          }
        });
      }
    };
    const openThread = async (href) => {
      if (!drawer) { location.href = href; return; }
      const request = ++drawerRequest;
      try {
        const r = await fetch(href, { headers: { 'X-Yap-Fragment': '1' }, credentials: 'same-origin' });
        const html = await r.text();
        if (request !== drawerRequest) return;
        if (!r.ok) { location.href = href; return; }
        drawer.innerHTML = html;
        drawer.hidden = false;
        convPane?.classList.add('has-thread');
        wireDrawer();
      } catch {
        if (request === drawerRequest) location.href = href;
      }
    };
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape' && drawer && !drawer.hidden && !drawer.contains(document.activeElement)) {
        closeThread();
      }
    });

    const syncThreadOnNewMsg = (m) => {
      const id = m.dataset.id;
      const rootId = m.dataset.root;
      if (!rootId || rootId === id) return;
      // Update or add the "N replies →" badge on the root message in the main stream.
      const rootEl = document.getElementById(`m${rootId}`);
      if (rootEl && !box?.dataset.threadRoot) {
        let a = rootEl.querySelector('.mh .thref');
        let n = 1;
        if (a) {
          const prev = parseInt(a.textContent, 10);
          n = isNaN(prev) ? 1 : prev + 1;
          a.classList.remove('sub');
        } else {
          a = document.createElement('a');
          a.className = 'thref';
          a.href = `${convPane?.dataset.href || location.pathname}/t/${rootId}`;
          a.dataset.thread = rootId;
          const rp = rootEl.querySelector('.mh .mh-grow') || rootEl.querySelector('.mh .rp');
          if (rp) rp.before(a);
          else rootEl.querySelector('.mh')?.append(a);
        }
        a.textContent = `${n} ${n === 1 ? 'reply' : 'replies'} →`;
      }
      // If the split drawer is open for this thread, append the reply live.
      const tmsgs = $('tmsgs');
      if (tmsgs && tmsgs.dataset.root === rootId && !document.getElementById(`tm${id}`)) {
        const clone = m.cloneNode(true);
        clone.id = `tm${id}`;
        clone.querySelector('.mh .thref')?.remove();
        clone.querySelector('.pinf')?.remove();
        tmsgs.append(clone);
        localizeMsgTimes(tmsgs);
        quotes(tmsgs);
        const cnt = $('tcount');
        if (cnt) cnt.textContent = `${tmsgs.querySelectorAll('.msg').length} msg`;
        const tform = $('tcomposer');
        if (tform) {
          const rt = tform.querySelector('input[name=reply_to]');
          const prevDef = rt.dataset.default;
          rt.dataset.default = id;
          if ((!rt.value || rt.value === prevDef) && !tform.querySelector('textarea').value) {
            rt.value = id;
            const lbl = tform.querySelector('.tlbl');
            if (lbl) lbl.textContent = `Replying in thread #${rootId} (↩ #${id})`;
          }
        }
        const tscroll = $('tscroll');
        if (tscroll) tscroll.scrollTop = tscroll.scrollHeight;
      }
    };

    const onMessage = (html) => {
      if (!box) return;
      const t = document.createElement('template');
      t.innerHTML = html.trim();
      const m = t.content.querySelector('.msg');
      if (!m || document.getElementById(m.id)) return;
      syncThreadOnNewMsg(m);
      if (box.dataset.threadRoot && m.dataset.root !== box.dataset.threadRoot) return;
      if (!atLatest) {
        pending++;
        status();
        return;
      }
      $('empty')?.remove();
      const wasNear = nearBottom();
      keep(() => {
        box.append(m);
        if (box.dataset.threadRoot) {
          $('thread-count').textContent = `${msgs().length} msg`;
          const rt = form?.querySelector('input[name=reply_to]');
          if (rt) {
            if (rt.value === rt.dataset.default && !form.querySelector('textarea').value) rt.value = m.dataset.id;
            rt.dataset.default = m.dataset.id;
          }
        }
        // Too many: drop the oldest, which can be loaded again.
        const all = msgs();
        if (!box.dataset.threadRoot && all.length > CAP && (wasNear || stick)) {
          for (let i = 0; i < all.length - CAP; i++) all[i].remove();
          older = Number(box.querySelector('.msg')?.dataset.id) || 0;
          showOlder();
        }
        decorate();
      });
      if (!wasNear && !stick) pending++;
      stick = false;
      markSeen();
      status();
    };

    const onActivity = (c, seq) => {
      const a = document.querySelector(`.side .item[data-conv="${c}"]`);
      if (!a) return;
      if (!(Number(a.dataset.seq) >= seq)) a.dataset.seq = seq;
      if (c === conv) markSeen();
      badge(a);
    };

    if (box) {
      decorate();
      if (location.hash) findTarget();
      if (!/^#m\d+$/.test(location.hash)) scroller.scrollTop = scroller.scrollHeight;
      markSeen();
      showOlder();
      status();
      scroller.addEventListener('scroll', () => {
        if (scroller.scrollTop < 300) loadOlder();
        if (nearBottom()) { pending = 0; markSeen(); }
        status();
      }, { passive: true });
      scroller.addEventListener('click', (e) => {
        if (e.target.closest('#older')) { e.preventDefault(); loadOlder(); }
      });
      box.addEventListener('click', (e) => {
        const th = e.target.closest('.thref');
        if (th && drawer) {
          e.preventDefault();
          openThread(th.href);
          return;
        }
        const b = e.target.closest('.qmore');
        if (!b) return;
        const open = b.closest('.quote').classList.toggle('open');
        b.setAttribute('aria-expanded', String(open));
        b.textContent = open ? 'Less' : '…';
      });
      // A link to a message, a quote's or a reply's, loads earlier pages
      // until it is shown.
      window.addEventListener('hashchange', () => { hunt = 0; findTarget(); });
      jump?.addEventListener('click', () => {
        if (!atLatest) { location.href = location.pathname; return; }
        pending = 0;
        scroller.scrollTo({ top: scroller.scrollHeight, behavior: 'smooth' });
      });
      document.addEventListener('visibilitychange', markSeen);
    }

    // ── Live ───────────────────────────────────────────────────────────
    const live = $('live');
    if (live && window.EventSource) {
      const say = (state, text) => {
        live.className = `pill js-only ${state}`;
        live.querySelector('.lbl').textContent = text;
        live.title = text; // narrow screens show only the dot
      };
      const es = new EventSource(live.dataset.stream);
      say('wait', 'Connecting');
      es.onopen = () => say('live', 'Live');
      es.onerror = () => {
        if (es.readyState === EventSource.CLOSED) say('down', 'Offline · reload');
        else say('wait', 'Reconnecting');
      };
      es.addEventListener('expired', () => {
        es.close();
        say('down', 'Session expired · sign in again');
        const link = document.createElement('a');
        link.href = location.href;
        link.target = '_blank';
        link.rel = 'noopener';
        link.textContent = 'Sign in again in a new tab';
        link.className = 'err';
        document.querySelector('main')?.prepend(link);
      });
      es.addEventListener('message', (e) => onMessage(e.data));
      es.addEventListener('activity', (e) => {
        const [c, seq] = e.data.split(' ');
        onActivity(c, Number(seq));
      });
      es.addEventListener('notice', (e) => {
        let n;
        try { n = JSON.parse(e.data); } catch { return; }
        const focusedHere = !document.hidden && document.hasFocus() && atLatest &&
          String(n.conv) === conv && (!box.dataset.threadRoot || String(n.root) === box.dataset.threadRoot);
        if (!focusedHere) {
          const item = document.querySelector(`.side .item[data-conv="${n.conv}"]`);
          if (item) {
            let at = item.querySelector('.at');
            if (!at) {
              at = document.createElement('span');
              at.className = 'at';
              at.title = 'Mentions of you';
              const un = item.querySelector('.un');
              if (un) un.before(at);
              else item.append(at);
            }
            const cur = parseInt((at.textContent || '').replace(/^@/, ''), 10) || 0;
            at.textContent = `@${cur + 1}`;
          } else {
            unlistedNotices++;
          }
          updateTitleBadge();
        }
        if (alertsEnabled() && !focusedHere) {
          let heading = `@${n.author} mentioned you in ${n.where}`;
          if (n.kind === 'dm') heading = `@${n.author} sent you a direct message`;
          else if (n.kind === 'reply') heading = `@${n.author} replied to you in ${n.where}`;
          try {
            const note = new Notification(heading, {
              body: n.excerpt || '',
              tag: `yap-notice-${n.id}`,
            });
            note.onclick = () => {
              window.focus();
              location.href = n.href;
              note.close();
            };
          } catch { /* ignore notification restrictions */ }
        }
      });
      const refreshExt = async (target, url) => {
        if (!target || target.contains(document.activeElement) || target.querySelector('details[open]')) return;
        try {
          const r = await fetch(url, { headers: { 'X-Yap-Fragment': '1' }, credentials: 'same-origin' });
          if (!r.ok) return;
          target.innerHTML = await r.text();
          target.hidden = !target.innerHTML.trim();
          localizeTimes(target);
        } catch { /* next event or reload updates it */ }
      };
      es.addEventListener('ext', (e) => {
        const page = $('ext-page');
        if (page && (e.data === '*' || page.dataset.ext === e.data)) {
          refreshExt($('ext-body'), location.pathname + location.search);
        }
        const cards = $('ext-cards');
        if (cards) refreshExt(cards, '/');
      });
    }

    // ── Writing ────────────────────────────────────────────────────────
    const form = $('composer');
    if (form) {
      const ta = form.querySelector('textarea');
      const rt = form.querySelector('input[name=reply_to]');
      const rep = $('replying');
      const clearReply = () => {
        rt.value = rt.dataset.default || '';
        rep.hidden = true;
      };
      const showError = (text) => {
        let p = form.querySelector('.err');
        if (!text) { p?.remove(); return; }
        if (!p) {
          p = document.createElement('p');
          p.className = 'err';
          p.setAttribute('role', 'alert');
          form.prepend(p);
        }
        p.textContent = text;
      };
      rep.querySelector('.x').addEventListener('click', clearReply);
      ta.addEventListener('keydown', (e) => {
        if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); form.requestSubmit(); }
        if (e.key === 'Escape') clearReply();
      });
      box?.addEventListener('click', (e) => {
        const b = e.target.closest('[data-reply]');
        if (!b) return;
        rt.value = b.dataset.reply;
        rep.querySelector('.lbl').textContent = `Replying to ${b.dataset.reply} · @${b.dataset.author}`;
        rep.hidden = false;
        ta.focus();
      });
      form.addEventListener('submit', async (e) => {
        e.preventDefault();
        if (!ta.value.trim()) return;
        const btn = form.querySelector('button.primary');
        btn.disabled = true;
        try {
          const r = await fetch(form.action, {
            method: 'POST',
            body: new URLSearchParams(new FormData(form)),
            headers: { 'X-Yap-Fetch': '1' },
            credentials: 'same-origin',
          });
          if (!r.ok) throw new Error((await r.text()).trim() || `HTTP ${r.status}`);
          ta.value = '';
          clearReply();
          showError('');
          if (!atLatest) { location.href = location.pathname; return; }
          stick = true;
          scroller.scrollTop = scroller.scrollHeight;
        } catch (err) {
          showError(err.message);
        } finally {
          btn.disabled = false;
          ta.focus();
        }
      });
    }
  });
})();
