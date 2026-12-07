// Progressive enhancement only: every page works without this file. It adds
// chart tooltips, the auto-refresh, and the small-screen filter toggle.
(() => {
  const $ = (s, el = document) => el.querySelector(s);
  const $$ = (s, el = document) => [...el.querySelectorAll(s)];

  // ---- tooltips -----------------------------------------------------------
  const tip = $('.tip');
  const showTip = (hit) => {
    const d = JSON.parse(hit.dataset.tip);
    tip.replaceChildren();
    const head = document.createElement('div');
    head.className = 'tip-head';
    head.append(d.t);
    if (d.sum) {
      const sum = document.createElement('strong');
      sum.textContent = d.sum;
      head.append(sum);
    }
    tip.append(head);
    for (const r of d.rows || []) {
      const row = document.createElement('div');
      row.className = 'tip-row';
      const sw = document.createElement('i');
      sw.className = 'sw ' + r.s;
      const name = document.createElement('span');
      name.textContent = r.l;
      const val = document.createElement('b');
      val.textContent = r.v;
      row.append(sw, name, val);
      tip.append(row);
    }
    tip.hidden = false;
    $$('.hit.on').forEach((h) => h.classList.remove('on'));
    hit.classList.add('on');
  };
  const place = (x, y) => {
    const pad = 14;
    const r = tip.getBoundingClientRect();
    let left = x + pad;
    let top = y + pad;
    if (left + r.width > innerWidth - 8) left = x - r.width - pad;
    if (top + r.height > innerHeight - 8) top = y - r.height - pad;
    tip.style.left = Math.max(8, left) + 'px';
    tip.style.top = Math.max(8, top) + 'px';
  };
  const hideTip = () => {
    tip.hidden = true;
    $$('.hit.on').forEach((h) => h.classList.remove('on'));
  };
  document.addEventListener('pointermove', (e) => {
    const hit = e.target.closest?.('.hit');
    if (!hit) {
      if (e.pointerType === 'mouse') hideTip();
      return;
    }
    if (!hit.classList.contains('on')) showTip(hit);
    place(e.clientX, e.clientY);
  });
  // Touch has no hover: a tap shows the column, a tap elsewhere hides it.
  document.addEventListener('pointerdown', (e) => {
    const hit = e.target.closest?.('.hit');
    if (hit && e.pointerType !== 'mouse') {
      showTip(hit);
      place(e.clientX, e.clientY);
    } else if (!hit) hideTip();
  });
  document.addEventListener('scroll', hideTip, { passive: true });

  // ---- filters ------------------------------------------------------------
  const form = $('[data-filters]');
  if (form) {
    for (const s of $$('.fields select', form)) s.addEventListener('change', () => form.requestSubmit());
    const custom = $('[data-custom]', form);
    custom?.addEventListener('click', () => {
      const dates = $('[data-dates]', form);
      dates.hidden = false;
      $$('input', dates).forEach((i) => (i.disabled = false));
      $('[data-range]', form).value = 'custom';
      $$('.ranges [aria-current]', form).forEach((a) => a.removeAttribute('aria-current'));
      custom.setAttribute('aria-current', 'true');
      $('input', dates).focus();
    });
    for (const d of $$('[data-dates] input', form)) d.addEventListener('change', () => {
      if ($('[name=from]', form).value) form.requestSubmit();
    });
    const toggle = $('[data-toggle]', form);
    toggle?.addEventListener('click', () => {
      const open = form.classList.toggle('open');
      toggle.setAttribute('aria-expanded', String(open));
    });
  }
  // The effective view, saved default included: building from location.href
  // would drop a default that the bare URL only implied.
  const current = () => new URL(location.pathname + '?' + (document.body.dataset.query || ''), location.origin);
  const bindBy = (root) => {
    for (const by of $$('[data-by]', root)) by.addEventListener('change', () => {
      const u = current();
      u.searchParams.set('by', by.value);
      location.href = u.toString();
    });
  };
  bindBy(document);

  // ---- saved default view -------------------------------------------------
  // A cookie, so the server applies it while rendering. Strict and path-wide;
  // it holds only filter names and values, nothing secret.
  const cookie = 'aicp_view';
  const setCookie = (value, maxAge) => {
    const secure = location.protocol === 'https:' ? '; Secure' : '';
    document.cookie = cookie + '=' + encodeURIComponent(value) + '; Path=/; Max-Age=' + maxAge + '; SameSite=Strict' + secure;
  };
  $('[data-save-default]')?.addEventListener('click', (e) => {
    setCookie(document.body.dataset.query || '', 60 * 60 * 24 * 365);
    e.currentTarget.textContent = 'Saved as your default';
  });
  document.addEventListener('click', (e) => {
    if (!e.target.closest?.('[data-forget-default]')) return;
    setCookie('', 0);
  });

  // ---- live refresh -------------------------------------------------------
  // The page refetches itself and swaps <main> in place, so scroll position,
  // an open filter panel and the tooltip survive. Hidden tabs do not poll:
  // a console left open overnight would otherwise query the ledger all night.
  const live = $('[data-live]');
  const pick = $('[data-refresh]');
  const stamp = $('[data-stamp]');
  const bar = $('[data-progress]');
  const main = $('[data-main]');
  if (!live || !pick || !main) return;

  const key = 'aicp.refresh';
  const fallback = document.body.dataset.page === 'overview' ? '30' : '0';
  pick.value = localStorage.getItem(key) ?? fallback;
  if (![...pick.options].some((o) => o.value === pick.value)) pick.value = fallback;

  let timer = 0;
  let due = 0;
  let frame = 0;
  let busy = false;

  const tick = () => {
    const every = Number(pick.value) * 1000;
    if (bar && every) bar.style.width = Math.min(100, 100 - ((due - Date.now()) / every) * 100) + '%';
    frame = requestAnimationFrame(tick);
  };

  const schedule = () => {
    clearTimeout(timer);
    cancelAnimationFrame(frame);
    const every = Number(pick.value) * 1000;
    const on = every > 0 && !document.hidden;
    live.classList.toggle('on', on);
    live.classList.toggle('paused', every > 0 && document.hidden);
    if (bar) bar.style.width = '0';
    if (!on) return;
    due = Date.now() + every;
    timer = setTimeout(refresh, every);
    if (!matchMedia('(prefers-reduced-motion: reduce)').matches) frame = requestAnimationFrame(tick);
  };

  const refresh = async () => {
    if (busy) return;
    busy = true;
    try {
      const res = await fetch(location.href, { headers: { Accept: 'text/html' }, credentials: 'same-origin' });
      if (!res.ok) throw new Error(res.status);
      const doc = new DOMParser().parseFromString(await res.text(), 'text/html');
      const next = doc.querySelector('[data-main]');
      if (!next) throw new Error('no main');
      const before = new Map($$('[data-k]', main).map((el) => [el.dataset.k, el.textContent]));
      const seen = new Set($$('.feed time', main).map((t) => t.getAttribute('datetime') + t.nextElementSibling?.textContent));
      main.replaceChildren(...next.childNodes);
      for (const el of $$('[data-k]', main)) {
        const was = before.get(el.dataset.k);
        if (was !== undefined && was !== el.textContent) el.classList.add('changed');
      }
      if (seen.size) for (const t of $$('.feed time', main)) {
        if (!seen.has(t.getAttribute('datetime') + t.nextElementSibling?.textContent)) t.parentElement.classList.add('fresh');
      }
      bindBy(main);
      const s = doc.querySelector('[data-stamp]');
      if (stamp && s) stamp.textContent = s.textContent;
    } catch {
      if (stamp) stamp.textContent = 'Refresh failed, retrying';
    } finally {
      busy = false;
      schedule();
    }
  };

  pick.addEventListener('change', () => {
    localStorage.setItem(key, pick.value);
    schedule();
  });
  document.addEventListener('visibilitychange', () => {
    // Coming back to a stale page refreshes at once instead of waiting a turn.
    if (!document.hidden && Number(pick.value) && Date.now() > due) refresh();
    else schedule();
  });
  schedule();
})();
