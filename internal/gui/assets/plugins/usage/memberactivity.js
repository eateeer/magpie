// Each native tab owns its request. Leaving the tab or changing the member
// cancels a slow reply before it can put the previous reading on screen.
function memberActivityPoll(visible, update) {
  let pending, timer;
  return async function poll() {
    clearTimeout(timer);
    pending?.abort();
    if (!visible()) return;
    const request = pending = new AbortController();
    const data = await api("usage/share/activity", undefined, undefined, request.signal).catch(() => null);
    if (request.signal.aborted || !visible()) return;
    pending = null;
    timer = setTimeout(poll, 3000);
    update(data?.members ? data : null);
  };
}

// Usage keeps the badge and time in one line across activity updates.
function memberActivityLine() {
  const line = el("span", "ps-live");
  line.append(el("span", "ps-badge"), el("span", "ps-last"));
  return line;
}

// Activity describes gateway work across all periods, even when the
// selected period has no completions. A failed reading cannot imply idle.
function showActivityBadge(badge, m, available) {
  const state = !available || !m ? "unknown" : m.active ? "active" :
    m.last && Date.now() - m.last < 300000 ? "recent" : "idle";
  badge.dataset.state = state;
  badge.textContent = { active: t("In use"), recent: t("Recently active"), idle: t("Idle"), unknown: t("Status unknown") }[state];
  if (state === "active" && m.active > 1) badge.textContent += " · " + t("{n} requests", { n: ledNum(m.active) });
  return state;
}

// Usage keeps both a relative time and the exact timestamp next to the badge.
function showMemberActivity(line, m, available) {
  const state = showActivityBadge(line.firstChild, m, available);
  const exact = (ms) => new Date(ms).toLocaleString(intlLang(), { hour12: false });
  const started = state === "active" && m.started ? t("Started at {at}", { at: exact(m.started) }) : "";
  const when = state === "active" ? t("Now") :
    m?.last ? ago(m.last) + " · " + exact(m.last) : m ? t("No usage yet") : "—";
  // The single-member line already says "In use" immediately before the time.
  line.lastChild.textContent = started || t("Last used {when}", { when });
}

if (mode === "panel" && !web) {
  // The Usage ledger is redrawn on filter changes. Reuse this line so
  // changing the period or provider never restarts the activity clock.
  const line = memberActivityLine();
  line.classList.add("pu-live");
  line.hidden = true;
  let member;
  const visible = () => panelTab === "stats" && !document.hidden &&
    !!panelUseMember && panelUseMember !== "other" && panelUseMember !== "unmatched";
  const poll = memberActivityPoll(visible, (data) => {
    // Keep a known last use on read failure, never across different IDs.
    if (data) member = data.members[panelUseMember];
    // Only resize the tray if the line appeared or its text reflowed.
    const height = line.offsetHeight;
    showMemberActivity(line, member, data?.available);
    line.hidden = false;
    if (line.offsetHeight !== height) fit();
  });
  // The picker changes its label before the ledger read has finished.
  function refresh() {
    if (member?.id !== panelUseMember) member = null;
    line.hidden = true;
    poll();
  }
  window.panelUseActivity = { line, refresh };
  document.addEventListener("visibilitychange", refresh);
}
