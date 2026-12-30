// Native direct sharing owns service controls and live activity. Historical
// requests, periods and token totals live in Usage.
if (mode === "panel" && !web) {
  const box = $("#panelShare");
  const host = el("div", "ps-host"), head = el("div", "ps-line ps-head");
  const note = el("div", "ps-note"), list = el("div", "list ps-members"), stamp = el("span", "ps-stamp");
  const count = el("b", "ps-count"), alert = el("div", "ps-note");
  const visible = () => panelTab === "share" && !document.hidden;
  const path = "usage/share/service";
  let service = {}, roster = new Map(), available = false, pending, timer, busy = false;
  let hostKey, listKey, enrolled = [];
  note.setAttribute("role", "status");
  alert.setAttribute("role", "alert");
  note.hidden = alert.hidden = true;

  // Use ordinary buttons so keyboard users can reach hover actions too.
  function button(label, run, cls = "text") {
    const b = el("button", cls, label);
    b.type = "button";
    b.onclick = run;
    return b;
  }
  const add = button(t("Add member"), () => addMember(), "text ps-add");
  add.prepend(svg(PLUS, 14, 1.8));
  head.append(el("b", "", t("Shared members")), count, el("span", "grow"), add);
  box.append(host, alert, head, note, list);
  // Keep the refresh cadence visible even when the roster scrolls.
  $("#pqAge").before(stamp);

  // Only known status codes reach the panel. Never render subprocess errors.
  function message(code) {
    return ({
      missing: t("Set up direct sharing in DSH first. Keep its local files."),
      occupied: t("Port in use. If DSH is running, quit it first."),
      conflict: t("Check the local IP and ports, then retry."),
      address: t("Enter a local network IP and a valid SSH port."),
      database: t("Cannot verify the original DSH database and host key."),
      settings: t("Cannot read or save sharing preferences."),
      busy: t("Sharing status changed. Try again."),
      invalid: t("Use 2–32 letters, numbers, hyphens or underscores."),
      duplicate: t("This login is already taken."),
      changed: t("This member changed. Reopen the editor."),
      control: t("Cannot manage members right now. Refresh and try again."),
    })[code] || t("Sharing failed. Check DSH and retry.");
  }

  // A running command is never replayed on a failed status refresh.
  async function command(body) {
    const data = await api(path, body);
    if (data?.issue) throw new Error(data.issue);
    return data;
  }

  // Modal forms are separate from polling, including the one-time invite.
  function editor(title, heading = el("b", "ps-title", title)) {
    const dialog = el("dialog", "ps-editor"), form = el("form");
    const fields = el("div", "ps-fields"), error = el("div", "ps-error"), actions = el("div", "ps-actions");
    const cancel = button(t("Cancel"), () => dialog.close());
    let saving = false;
    dialog.setAttribute("aria-label", title);
    dialog.onkeydown = (e) => { if (e.key === "Escape") e.stopPropagation(); };
    dialog.oncancel = (e) => { if (saving) e.preventDefault(); };
    dialog.onclose = () => dialog.remove();
    error.setAttribute("role", "alert");
    error.hidden = true;
    actions.append(el("span", "grow"), cancel);
    form.append(heading, fields, error, actions);
    form.onsubmit = (e) => e.preventDefault();
    dialog.append(form);
    document.body.append(dialog);
    // Prevent duplicate submissions even on a slow start or password reset.
    function submit(label, body) {
      const save = button(label, null, "text primary");
      save.type = "submit";
      actions.append(save);
      form.onsubmit = async (event) => {
        event.preventDefault();
        if (saving) return;
        saving = true;
        const enabled = form.querySelectorAll("button:enabled,input:enabled");
        for (const b of enabled) b.disabled = true;
        try {
          const result = await command(body());
          dialog.close();
          if (result?.invite) showInvite(result.invite);
          refreshAll();
        } catch (err) {
          error.hidden = false;
          error.textContent = message(err.message);
          for (const b of enabled) b.disabled = false;
        } finally { saving = false; }
      };
    }
    // Announce the heading first on action sheets. Tab still visits every control.
    function show() {
      if (!fields.querySelector("input, textarea")) {
        heading.tabIndex = -1;
        heading.autofocus = true;
      }
      dialog.showModal();
    }
    return { dialog, fields, actions, cancel, submit, show };
  }

  // Never put the password-bearing URI into status messages or local storage.
  function showInvite(uri) {
    const e = editor(t("Connection link"));
    const field = el("textarea", "words");
    field.readOnly = true;
    field.value = uri;
    field.rows = 4;
    field.setAttribute("aria-label", t("Connection link"));
    e.fields.append(el("p", "", t("Includes a password. Copy it now and send it privately.")), field);
    const copyLink = button(t("Copy"), async () => {
      if (await copyQuietly(uri)) copyLink.textContent = t("Copied");
      else { field.focus(); field.select(); }
    }, "text primary");
    e.cancel.textContent = t("Close");
    e.actions.append(copyLink);
    e.show();
  }

  // Only a deliberate override changes the endpoint seen by friends.
  function configure() {
    const e = editor(t("Direct address"));
    const ip = el("input", "words"), port = el("input", "words");
    ip.value = service.host || "";
    ip.required = true;
    ip.setAttribute("aria-label", "IP");
    port.type = "number";
    port.min = "1";
    port.max = "65535";
    port.required = true;
    port.value = service.port || "";
    port.setAttribute("aria-label", t("Sharing SSH port"));
    e.fields.append(el("p", "", t("Changing this address requires friends to update their connection.")), "IP", ip, t("Sharing SSH port"), port);
    const reset = button(t("Use DSH address"), () => {
      ip.required = port.required = false;
      ip.value = port.value = "";
      e.dialog.querySelector("form").requestSubmit();
    });
    if (service.custom) e.actions.prepend(reset);
    e.submit(t("Save"), () => ({ action: "configure", host: ip.value.trim(), port: Number(port.value) }));
    e.show();
  }

  // Login names remain stable. The pencil edits only the local label.
  function addMember() {
    const e = editor(t("Add member")), input = el("input", "words");
    input.required = true;
    input.maxLength = 32;
    input.placeholder = t("Login name");
    input.setAttribute("aria-label", input.placeholder);
    input.autocomplete = "off";
    e.fields.append(input, el("p", "", message("invalid")));
    e.submit(t("Add member"), () => ({ action: "create", name: input.value.trim() }));
    e.show();
    input.focus();
  }

  // Keep the original login visible when two members share a nickname.
  function memberIdentity(m) {
    const identity = el("div", "ps-identity"), name = el("div", "", el("b", "", usageMemberLabel(m)));
    const person = svg("M10.6 5a2.6 2.6 0 1 1-5.2 0 2.6 2.6 0 1 1 5.2 0ZM2.8 13.6c0-5.3 10.4-5.3 10.4 0", 20, 1.25);
    if (m.remark && m.remark !== m.name) {
      const login = el("p", "", t("Login name"));
      login.append(" ", el("bdi", "acct-raw", m.name));
      name.append(login);
    }
    identity.append(el("span", "ps-avatar", person), name);
    if (m.banned) identity.append(el("span", "ps-disabled", t("Member disabled")));
    return identity;
  }

  // Confirm against the same login and opaque ID, never the displayed nickname.
  function confirmAction(label, detail, action, m) {
    const e = editor(label);
    if (m) e.fields.append(memberIdentity(m));
    e.fields.append(el("p", "", detail));
    if (action === "delete") e.dialog.classList.add("ps-delete");
    e.submit(label, () => m ? { action, id: m.id, name: m.name } : { action });
    e.show();
  }

  // Preserve exclusions for agents that are missing or globally disabled.
  async function permissions(m) {
    const e = editor(t("Agent access"));
    const disabled = new Set(m.disabledAgents || []);
    e.fields.append(memberIdentity(m), el("p", "", t("Loading…")));
    e.show();
    try {
      const { agents } = await command({ action: "agents" });
      if (!e.dialog.open) return;
      // Keep long permission lists scrollable without hiding Save or Cancel.
      const choices = el("div", "ps-choices");
      for (const a of agents.filter((a) => a.installed && !a.globallyDisabled)) {
        const [row, box] = tick(a.name || a.id, !disabled.has(a.id));
        box.onchange = () => box.checked ? disabled.delete(a.id) : disabled.add(a.id);
        choices.append(row);
      }
      if (!choices.childElementCount) e.fields.lastChild.textContent = t("No agents available.");
      else {
        e.fields.lastChild.replaceWith(choices);
        e.submit(t("Save"), () => ({ action: "permissions", id: m.id, name: m.name, disabledAgents: [...disabled] }));
      }
    } catch { e.fields.lastChild.textContent = message("control"); }
  }

  // Use the tray's grouped rows, with permanent deletion in its own group.
  function manage(m) {
    const heading = memberIdentity(m), e = editor(usageMemberLabel(m), heading);
    e.dialog.classList.add("ps-menu");
    e.cancel.className = "icon winclose";
    e.cancel.setAttribute("aria-label", t("Close"));
    e.cancel.replaceChildren(svg(CROSS, 14, 1.8));
    heading.append(e.cancel);
    e.actions.remove();
    const access = el("div", "list"), removal = el("div", "list");
    e.fields.append(access, removal);
    // Selecting a row only opens its editor. Changes require a separate submit.
    function row(action, label, icon, detail) {
      const item = button(label, () => {
        e.dialog.close();
        if (action === "permissions") permissions(m);
        else confirmAction(label, detail, action, m);
      }, "ps-option");
      item.dataset.action = action;
      item.prepend(svg(icon, 17, 1.35));
      item.append(svg(CHEV_R, 14));
      (action === "delete" ? removal : access).append(item);
    }
    row("permissions", t("Agent access"), SHIELD + "M5.7 7.8l1.6 1.6 3.1-3.2");
    row("password", t("Reset password"), "M7 5.5A3.5 3.5 0 1 1 10.5 9h-1L8 10.5H6.5V12H5v2H2v-3l5-5.5ZM11 5h.1",
      t("The old password will stop working. Send the new link to this member."));
    if (m.banned) row("enable", t("Enable member"), PLAY_ICON, t("The original login will work again."));
    else row("disable", t("Disable member"), "M2 8a6 6 0 1 1 12 0 6 6 0 1 1-12 0ZM6.3 5.8v4.4M9.7 5.8v4.4",
      t("This member will no longer be able to sign in."));
    row("delete", t("Delete member"), "M2 4.5h12M6 4.5V2h4v2.5M4 4.5l.6 9.5h6.8l.6-9.5M6.8 7v4M9.2 7v4",
      t("This permanently deletes the DSH account and its session links."));
    e.show();
  }

  // Force an immediate ledger read even if Usage was opened a moment ago.
  function viewUsage(m) {
    panelUseProvider = panelUseComputer = panelUseDay = "";
    panelUseMember = m.id;
    panelUse = null;
    setPanelTab("stats");
  }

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
        const row = service.members?.find((m) => m.id === id);
        if (row) row.remark = result.remark;
        if (panelUse?.members) {
          const pick = panelUse.members.find((m) => m.id === id);
          if (pick) pick.remark = result.remark;
        }
        panelUseAt = -Infinity;
        paintMembers();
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

  // Rebuild controls only on a state transition so focus survives polling.
  function paintHost() {
    const { state, host: ip, port, automatic, custom, issue } = service;
    const key = JSON.stringify([state, ip, port, automatic, custom, issue, busy]);
    if (hostKey === key) return;
    hostKey = key;
    const running = state === "running", changing = ["starting", "restarting", "stopping"].includes(state);
    const locked = changing || running || busy;
    const blocked = ["missing", "settings", "occupied", "address", "unknown"].includes(state);
    const bar = el("div", "ps-line ps-toolbar"), config = el("div", "list ps-config");
    const stateLabel = running ? t("Sharing is on") : changing ? t("Updating…") : state === "occupied" ? t("Port in use") : t("Sharing is off");
    const toggle = button(running ? t("Stop direct sharing") : t("Start sharing"), () => {
      if (running) confirmAction(t("Stop direct sharing"), t("Connected friends will be disconnected."), "stop");
      else change({ action: "start" });
    }, "ps-toggle");
    toggle.disabled = changing || busy || blocked;
    bar.append(el("b", "ps-state", stateLabel), el("span", "grow"), toggle);
    host.dataset.state = state;
    host.replaceChildren(bar, config);
    if (ip && port) {
      const address = el("div", "ps-line ps-address");
      const target = (ip.includes(":") ? "[" + ip + "]" : ip) + ":" + port;
      const edit = button(t("Edit"), configure);
      edit.disabled = locked;
      const copyAddress = button(t("Copy"), () => copy(target, t("Direct address"), copyAddress));
      address.append(el("code", "acct-raw", target), el("span", "grow"), copyAddress, edit);
      config.append(address);
    }
    if (issue || (!running && !changing && state !== "stopped")) host.append(el("p", "ps-warning", message(issue || state)));
    // Toggling the preference does not change the current session.
    const label = t("Start sharing with Magpie");
    const line = el("label", "ps-auto", label), check = libSwitch("ps-auto-switch", automatic, label);
    check.disabled = busy || state === "unknown" || (state === "missing" && !automatic);
    check.onclick = () => change({ action: "automatic", automatic: !automatic });
    line.append(check);
    config.append(line);
    add.disabled = !running || !!issue || busy;
  }

  // Omit today's date in the tray, but keep older times unambiguous.
  function activityTime(ms) {
    const date = new Date(ms);
    if (date.toDateString() !== new Date().toDateString()) return date.toLocaleString(intlLang(), { hour12: false });
    return dateFmt({ hourCycle: "h23", hour: "2-digit", minute: "2-digit", second: "2-digit" }).format(date);
  }

  // Leave the last known use visible when a fresh observation fails.
  function activityDetail(m, state) {
    if (state !== "active") {
      if (m?.last) return t("Last used at {at}", { at: activityTime(m.last) });
      return state === "unknown" ? "" : t("No usage recorded");
    }
    const started = m.started ? t("Started {at}", { at: activityTime(m.started) }) : "";
    return [started, m.model, m.queued && t("{n} queued", { n: ledNum(m.queued) }),
      m.upstream && t("{n} upstream", { n: ledNum(m.upstream) })].filter(Boolean).join(" · ");
  }

  // The roster from the child also includes suspended accounts. An external
  // service can still be observed through the existing read-only activity feed.
  function paintMembers() {
    const members = service.members || [...roster.values()];
    const key = JSON.stringify([service.state, !!service.members, members.map((m) => [m.id, m.name, m.remark, m.banned, m.disabledAgents])]);
    if (key !== listKey) {
      listKey = key;
      list.replaceChildren();
      enrolled = [];
      if (!members.length) list.append(el("div", "none", t("No shared members yet.")));
      for (const m of members) {
        const row = el("div", "ps-member"), top = el("div", "ps-line"), name = el("span", "ps-name");
        // Keep the badge and both actions together when translated labels wrap.
        const actions = el("div", "ps-actions"), badge = el("span", "ps-badge");
        // Keep equal nicknames distinguishable without repeating logins in every row.
        const label = el("span", "acct-raw", usageMemberLabel(m));
        label.title = m.remark ? m.remark + " (" + m.name + ")" : m.name;
        name.append(label);
        const edit = button("", () => editRemark(m), "ps-edit");
        edit.title = t("Edit nickname");
        edit.setAttribute("aria-label", t("Edit nickname for {name}", { name: m.name }));
        edit.append(svg(PENCIL, 13));
        name.append(edit);
        actions.append(badge, button(t("Usage"), () => viewUsage(m), "text ps-usage"));
        if (service.members) actions.append(button(t("Manage"), () => manage(m), "text ps-manage"));
        top.append(name, actions);
        row.append(top);
        if (m.banned) badge.textContent = t("Member disabled");
        else {
          const detail = el("div", "ps-detail");
          row.append(detail);
          enrolled.push({ id: m.id, badge, detail });
        }
        list.append(row);
      }
    }
    let active = 0;
    for (const { id, badge, detail } of enrolled) {
      const m = roster.get(id);
      const state = showActivityBadge(badge, m, available);
      if (state === "active") active++;
      detail.textContent = activityDetail(m, state);
      detail.hidden = !detail.textContent;
    }
    const total = t("Members: {total}", { total: ledNum(members.length) });
    count.textContent = total + " · " + (available ? t("{active} in use", { active: ledNum(active) }) : t("Status unknown"));
    stamp.textContent = available ? t("Activity updates every 3 seconds") : t("Activity unavailable");
    fit();
  }

  // Use the same activity clock as the single-member view in Usage.
  const pollActivity = memberActivityPoll(visible, (data) => {
    if (data) roster = new Map(Object.entries(data.members));
    available = !!data?.available;
    note.textContent = !data ? t("Could not read member activity. Retrying…") :
      !available ? t("Gateway unavailable. Activity is unknown.") :
      data.unmatched ? t("Unmatched oar requests in progress: {n}", { n: ledNum(data.unmatched) }) : "";
    note.hidden = !note.textContent;
    paintMembers();
  });

  // Cancel stale replies on tab changes and after a successful command.
  async function readHost() {
    clearTimeout(timer);
    pending?.abort();
    if (!visible()) return;
    const request = pending = new AbortController();
    const next = await api(path, undefined, undefined, request.signal).catch(() => null);
    if (request.signal.aborted || !visible()) return;
    service = next?.state ? next : { state: "unknown" };
    paintHost();
    paintMembers();
    timer = setTimeout(readHost, ["starting", "restarting", "stopping"].includes(service.state) ? 600 : 3000);
  }

  // The launch switch is independent of a one-off start or stop.
  async function change(body) {
    busy = true;
    alert.hidden = true;
    paintHost();
    try { await command(body); }
    catch (err) { alert.hidden = false; alert.textContent = message(err.message); }
    finally { busy = false; refreshAll(); }
  }

  // Both clocks stop when the tray is hidden.
  function refreshAll() {
    pollActivity();
    readHost();
  }
  window.panelShareShown = () => {
    box.hidden = panelTab !== "share";
    stamp.hidden = box.hidden;
    refreshAll();
  };
  document.addEventListener("visibilitychange", window.panelShareShown);
  window.panelShareShown();
}
