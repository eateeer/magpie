// The native panel reads totals and gateway activity separately. An active
// first request can precede a member's first row in the usage log.
if (mode === "panel" && !web) {
  const box = $("#panelShare");
  const bar = el("div", "pu-bar"), content = el("div", "ps-content");
  const note = el("div", "ps-note"), stamp = el("div", "ps-stamp");
  const liveStamp = el("span"), usageStamp = el("span");
  note.setAttribute("role", "status");
  note.hidden = true;
  stamp.append(liveStamp, usageStamp);
  // A period affects the ledger only. Last use always covers the whole log.
  let period = "today", withCache = false, members = null;
  let roster = new Map(), available = false, known = false;
  let pending = null, activity = null, timer = 0, liveTimer = 0;
  const visible = () => panelTab === "share" && !document.hidden;
  const tokens = (x) => tokensOf(x) + (withCache ? x.cache_read + x.cache_write : 0);
  const cache = el("button", "ps-cache", t("With cache"));
  cache.type = "button";
  cache.setAttribute("aria-pressed", "false");
  cache.onclick = () => {
    withCache = !withCache;
    cache.setAttribute("aria-pressed", String(withCache));
    if (members) paint();
  };
  const reload = el("button", "text", t("Refresh"));
  reload.type = "button";
  reload.onclick = refreshAll;
  const periods = segs(PANEL_USE_PERIODS.map(([id, label]) => [id, t(label)]), period, (id) => {
    if (period === id) return;
    period = id;
    members = null;
    usageStamp.textContent = "";
    read();
  });
  bar.append(periods, el("span", "grow"), cache, reload);
  box.append(bar, note, content, stamp);

  // The editor lives outside the polling list to preserve drafts and focus.
  function editRemark(member) {
    const dialog = el("dialog", "ps-editor"), form = el("form");
    const heading = el("label", "", t("Edit nickname"));
    const login = el("div", "acct-raw", member.name);
    const input = el("input", "words"), error = el("div", "ps-error");
    const actions = el("div", "ps-actions");
    const reset = el("button", "text", t("Restore login"));
    const cancel = el("button", "text", t("Cancel"));
    const save = el("button", "text primary", t("Save"));
    dialog.setAttribute("aria-label", heading.textContent);
    input.id = heading.htmlFor = "psRemark";
    input.autocomplete = "off";
    input.placeholder = t("Name or nickname");
    input.maxLength = 40;
    input.value = member.remark || "";
    error.setAttribute("role", "alert");
    error.hidden = true;
    reset.type = cancel.type = "button";
    save.type = "submit";
    actions.append(reset, el("span", "grow"), cancel, save);
    form.append(heading, login, input, el("p", "", t("Only changes the name shown in Magpie on this device.")), error, actions);
    dialog.append(form);
    document.body.append(dialog);
    dialog.onclose = () => dialog.remove();
    cancel.onclick = () => dialog.close();
    reset.onclick = () => { input.value = ""; form.requestSubmit(); };
    // Escape dismisses this editor without closing the enclosing tray panel.
    dialog.onkeydown = (event) => { if (event.key === "Escape") event.stopPropagation(); };
    dialog.oncancel = (e) => { if (save.disabled) e.preventDefault(); };
    // Check the ID and original login again on the host before changing a label.
    form.onsubmit = async (event) => {
      event.preventDefault();
      if (save.disabled) return;
      save.disabled = reset.disabled = cancel.disabled = true;
      const { id, name } = member;
      try {
        const result = await api("usage/share/remark", { id, name, remark: input.value.trim() });
        dialog.close();
        // No names or IDs are stored in the webview or sent to other devices.
        try { localStorage.setItem("magpie.share.changed", String(Date.now())); } catch {}
        if (roster.has(id)) roster.get(id).remark = result.remark;
        const row = members?.find((m) => m.id === id);
        if (row) row.remark = result.remark;
        if (members) paint();
        refreshAll();
      } catch (err) {
        error.textContent = err.status === 409 ? t("This member changed. Reopen the editor.") : t("Could not save the nickname on this device.");
        error.hidden = false;
        save.disabled = reset.disabled = cancel.disabled = false;
      }
    };
    dialog.showModal();
    input.select();
  }

  // Only a live roster entry may be edited. A history-only row can belong
  // to a disabled account and must never acquire a replacement's label.
  function line(g, member) {
    const row = el(member && g.models?.length ? "summary" : "div", "ps-line");
    const name = el("span", "ps-name");
    if (member && g.models?.length) name.append(svg(CHEV_R, 12, 1.6));
    name.append(el("span", member && g.name ? "acct-raw" : "", member ? usageMemberLabel(g) : g.name || t("Unknown")));
    if (member && roster.has(g.id)) {
      const edit = el("button", "ps-edit");
      edit.type = "button";
      edit.title = t("Edit nickname");
      edit.setAttribute("aria-label", t("Edit nickname for {name}", { name: g.name }));
      edit.append(svg(PENCIL, 13));
      edit.onclick = (e) => { e.stopPropagation(); e.preventDefault(); editRemark(g); };
      name.append(edit);
    }
    const totals = el("span", "ps-counts");
    totals.append(el("span", "", t(g.calls === 1 ? "{n} request" : "{n} requests", { n: ledNum(g.calls) })), el("b", "", t("{n} tokens", { n: ledNum(tokens(g)) })));
    row.append(name, totals);
    if (member) {
      row.append(el("span", "ps-models", g.models?.length ? g.models.map((m) => m.name || t("Unknown")).join(" · ") : t("No completed requests in this period.")));
      if (g.name) {
        const live = el("span", "ps-live");
        live.memberID = g.id;
        live.append(el("span", "ps-badge"), el("span", "ps-last"));
        row.append(live);
      }
    }
    const parts = el("span", "ps-parts");
    for (const [label, key] of [["Input", "input"], ["Output", "output"], ["Cache read", "cache_read"], ["Cache write", "cache_write"]]) {
      parts.append(el("span", "", t(label) + " " + ledNum(g[key])));
    }
    row.append(parts);
    return row;
  }

  // Keep details expanded by ID through period refreshes, renames and edits.
  function paint() {
    const open = new Set([...content.querySelectorAll("details[open]")].map((d) => d.memberID));
    const calls = members.reduce((n, m) => n + m.calls, 0);
    const total = members.reduce((n, m) => n + tokens(m), 0);
    const summary = el("div", "pu-tot ps-totals");
    for (const [label, value] of [[t("In use / Members"), "—"], [t("Requests"), ledNum(calls)], [withCache ? t("tokens with cache") : t("Tokens without cache"), ledNum(total)]]) {
      const tile = el("div", "blk");
      tile.append(el("span", "k", label), el("span", "v", value));
      summary.append(tile);
    }
    const list = el("div", "list");
    const rows = members.filter((m) => m.name);
    const seen = new Set(rows.map((m) => m.id));
    for (const id of roster.keys()) {
      if (!seen.has(id)) rows.push({ id, calls: 0, input: 0, output: 0, cache_read: 0, cache_write: 0, models: [] });
    }
    rows.push(...members.filter((m) => !m.name));
    for (const m of rows) {
      const group = el(m.models?.length ? "details" : "div", "ps-member");
      group.memberID = m.id;
      group.open = open.has(m.id);
      group.append(line({ ...m, ...roster.get(m.id) }, true));
      for (const model of m.models || []) group.append(line(model, false));
      group.ontoggle = () => { if (visible()) fit(); };
      list.append(group);
    }
    const help = el("p", "usage-note", t("Included in oar. Only sessions linked to one DSH member are assigned."));
    content.replaceChildren(summary, rows.length ? list : el("div", "none", t("No oar requests in this period.")), help);
    paintActivity();
  }

  // The gateway reports work, not device presence. A failed observation
  // must never turn all members idle, or lose their last known activity.
  function paintActivity() {
    const busy = [...roster.values()].filter((m) => m.active > 0).length;
    const count = content.querySelector(".ps-totals .v");
    if (count) count.textContent = (available ? ledNum(busy) : "—") + " / " + (known ? ledNum(roster.size) : "—");
    const exact = (ms) => new Date(ms).toLocaleString(intlLang(), { hour12: false });
    for (const live of content.querySelectorAll(".ps-live")) {
      const m = roster.get(live.memberID);
      const state = !available || !m ? "unknown" : m.active ? "active" :
        m.last && Date.now() - m.last < 300000 ? "recent" : "idle";
      const badge = live.firstChild;
      badge.dataset.state = state;
      badge.textContent = { active: t("In use"), recent: t("Recently active"), idle: t("Idle"), unknown: t("Status unknown") }[state];
      if (state === "active" && m.active > 1) badge.textContent += " · " + t("{n} requests", { n: ledNum(m.active) });
      const when = state === "active" ? t("Now") + (m.started ? " · " + t("Started at {at}", { at: exact(m.started) }) : "") :
        m?.last ? ago(m.last) + " · " + exact(m.last) : m ? t("No usage yet") : "—";
      live.lastChild.textContent = t("Last used {when}", { when });
    }
    fit();
  }

  // Status polls update just the badges unless the roster or labels changed.
  async function pollActivity() {
    clearTimeout(liveTimer);
    activity?.abort();
    if (!visible()) return;
    const request = activity = new AbortController();
    let changed = false;
    try {
      const data = await api("usage/share/activity", undefined, undefined, request.signal);
      if (request.signal.aborted || !visible()) return;
      if (!data?.members) throw Error();
      const next = new Map(Object.entries(data.members));
      changed = next.size !== roster.size || [...next].some(([id, m]) => {
        const old = roster.get(id);
        return !old || old.name !== m.name || old.remark !== m.remark;
      });
      known = true;
      roster = next;
      available = data.available;
      note.textContent = !available ? t("Gateway unavailable. Activity is unknown.") :
        data.unmatched ? t("Unmatched oar requests in progress: {n}", { n: ledNum(data.unmatched) }) : "";
    } catch {
      if (request.signal.aborted) return;
      available = false;
      note.textContent = t("Could not read member activity. Retrying…");
    } finally {
      if (activity === request) {
        activity = null;
        if (visible()) liveTimer = setTimeout(pollActivity, 3000);
      }
    }
    note.hidden = !note.textContent;
    liveStamp.textContent = available ? t("Activity updates every 3 seconds") : t("Activity unavailable");
    if (changed && members) paint(); else paintActivity();
  }

  // Ignore replies belonging to an older period, tab or window.
  async function read() {
    clearTimeout(timer);
    pending?.abort();
    if (!visible()) return;
    const request = pending = new AbortController();
    reload.disabled = true;
    if (!members) {
      content.replaceChildren(el("div", "none", t("Loading…")));
      fit();
    }
    try {
      const rows = await api("usage/share?period=" + period + usageZoneQ(), undefined, undefined, request.signal);
      if (!visible() || request.signal.aborted) return;
      if (!Array.isArray(rows)) throw Error();
      usageStamp.textContent = t("Usage updated at {at}", { at: new Date().toLocaleTimeString(intlLang(), { hour12: false }) });
      if (JSON.stringify(rows) !== JSON.stringify(members)) {
        members = rows;
        paint();
      }
    } catch {
      if (request.signal.aborted) return;
      members = null;
      usageStamp.textContent = "";
      content.replaceChildren(el("div", "none", t("Could not read shared usage. Try refreshing.")));
      fit();
    } finally {
      if (pending === request) {
        pending = null;
        reload.disabled = false;
        if (visible()) timer = setTimeout(read, 30000);
      }
    }
  }
  // Each loop cancels its outstanding work when the panel is hidden.
  function refreshAll() {
    pollActivity();
    read();
  }
  window.panelShareShown = () => {
    box.hidden = panelTab !== "share";
    refreshAll();
  };
  document.addEventListener("visibilitychange", window.panelShareShown);
  window.panelShareShown();
}
