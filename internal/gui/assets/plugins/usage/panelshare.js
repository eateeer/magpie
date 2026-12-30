// The desktop panel reads member totals only while its Sharing tab is in
// sight. It never needs the request ledger, prompts, or DSH session IDs.
if (mode === "panel" && !web) {
  const box = $("#panelShare");
  const bar = el("div", "pu-bar"), content = el("div", "ps-content");
  // Keep the panel's selection independent of the Usage chart.
  let period = "today", withCache = false, members = null;
  let pending = null, timer = 0;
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
  reload.onclick = () => read();
  // Use the same period labels, day bounds and cache convention as Usage.
  const periods = segs(PANEL_USE_PERIODS.map(([id, label]) => [id, t(label)]), period, (id) => {
    if (period === id) return;
    period = id;
    members = null;
    read();
    fit();
  });
  bar.append(periods, el("span", "grow"), cache, reload);
  box.append(bar, content);

  // Exact numbers on each row allow comparison even when a retry was
  // billed tokens without counting as a second call.
  function line(g, member) {
    const row = el(member ? "summary" : "div", "ps-line");
    const name = el("span", "ps-name");
    if (member) name.append(svg(CHEV_R, 12, 1.6));
    name.append(el("span", member && g.name ? "acct-raw" : "", g.name || t(member ? "Unmatched oar" : "Unknown")));
    const totals = el("span", "ps-counts");
    totals.append(el("span", "", t(g.calls === 1 ? "{n} request" : "{n} requests", { n: ledNum(g.calls) })), el("b", "", t("{n} tokens", { n: ledNum(tokens(g)) })));
    row.append(name, totals);
    if (member) row.append(el("span", "ps-models", g.models.map((m) => m.name || t("Unknown")).join(" · ")));
    const parts = el("span", "ps-parts");
    for (const [label, key] of [["Input", "input"], ["Output", "output"], ["Cache read", "cache_read"], ["Cache write", "cache_write"]]) {
      parts.append(el("span", "", t(label) + " " + ledNum(g[key])));
    }
    row.append(parts);
    return row;
  }

  // A model expansion belongs to a member, even if a poll changes the
  // order. Keep names out of localStorage and out of HTML strings.
  function paint() {
    const open = new Set([...content.querySelectorAll("details[open]")].map((d) => d.memberName));
    const active = members.filter((m) => m.name).length;
    const calls = members.reduce((n, m) => n + m.calls, 0);
    const total = members.reduce((n, m) => n + tokens(m), 0);
    const summary = el("div", "pu-tot ps-totals");
    for (const [label, n] of [["Active members", active], ["Requests", calls], [withCache ? "tokens with cache" : "Tokens", total]]) {
      const tile = el("div", "blk");
      tile.append(el("span", "k", t(label)), el("span", "v", ledNum(n)));
      summary.append(tile);
    }
    const list = el("div", "list");
    for (const m of members) {
      const group = el("details", "ps-member");
      group.memberName = m.name;
      group.open = open.has(m.name);
      group.append(line(m, true));
      for (const model of m.models) group.append(line(model, false));
      group.ontoggle = () => { if (visible()) fit(); };
      list.append(group);
    }
    const note = el("p", "usage-note", t("Included in oar. Only sessions linked to one DSH member are assigned."));
    if (members.length) content.replaceChildren(summary, list, note);
    else content.replaceChildren(el("div", "none", t("No oar requests in this period.")));
    fit();
  }

  // Forget replies for a previous period, a closed panel or an older read.
  async function read() {
    clearTimeout(timer);
    pending?.abort();
    if (!visible()) return;
    const request = pending = new AbortController();
    reload.disabled = true;
    if (!members) content.replaceChildren(el("div", "none", t("Loading…")));
    try {
      const rows = await api("usage/share?period=" + period + usageZoneQ(), undefined, undefined, request.signal);
      if (!visible() || request.signal.aborted) return;
      if (!Array.isArray(rows)) throw new Error();
      if (JSON.stringify(rows) !== JSON.stringify(members)) {
        members = rows;
        paint();
      }
    } catch {
      if (!visible() || request.signal.aborted) return;
      members = null;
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
  // setPanelTab also runs on initial mount, before this script loads.
  window.panelShareShown = () => {
    box.hidden = panelTab !== "share";
    read();
  };
  document.addEventListener("visibilitychange", window.panelShareShown);
  window.panelShareShown();
}
