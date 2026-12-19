// "Load into the editor": copy an old plan version into the textarea.
document.addEventListener("click", async (ev) => {
  const b = ev.target.closest("[data-load]");
  if (!b) return;
  const res = await fetch(document.getElementById(b.dataset.load).value);
  if (res.ok) {
    const t = document.getElementById(b.dataset.into);
    t.value = await res.text();
    t.dispatchEvent(new Event("input", { bubbles: true }));
  }
});

// Remember if the user typed in a form, so a reload never loses it.
let dirty = false;
document.addEventListener("input", (ev) => { if (ev.target.closest("form[data-track]")) dirty = true; });

// Refresh the live parts of the page when the server says something changed.
// Forms are never live, so typing is never lost. When the task reaches or
// leaves a gate, reload so the right form shows (unless the user is typing).
(function () {
  const live = () => document.querySelectorAll("[data-live][id]");
  if (!live().length) return;
  async function update() {
    try {
      const res = await fetch(location.href, { headers: { "X-Refresh": "1" }, signal: AbortSignal.timeout(10000) });
      if (!res.ok) return;
      const doc = new DOMParser().parseFromString(await res.text(), "text/html");
      const cur = document.getElementById("state"), next = doc.getElementById("state");
      if (cur && next && cur.dataset.gate !== next.dataset.gate && !dirty) {
        location.reload();
        return;
      }
      live().forEach((el) => {
        const next = doc.getElementById(el.id);
        if (next && next.innerHTML !== el.innerHTML) el.innerHTML = next.innerHTML;
      });
      document.dispatchEvent(new Event("smc:refresh")); // gantt.js redraws
      document.title = doc.title;
    } catch (e) { /* server restarting; we refresh when it is back */ }
  }

  // One refresh at a time. A change during one may have come too late for it,
  // so one more follows.
  let busy = false, again = false;
  async function refresh() {
    if (document.hidden) return;
    if (busy) {
      again = true;
      return;
    }
    busy = true;
    await update();
    busy = false;
    if (again) {
      again = false;
      refresh();
    }
  }

  // The stream of changes. Browsers allow only a few connections per host, so
  // a hidden tab has none. gantt.js reads the marker's state.
  const conn = document.getElementById("conn");
  let source = null, retry = 0;
  function mark(text, state) {
    conn.textContent = text;
    conn.dataset.state = state;
  }
  function disconnect() {
    clearTimeout(retry);
    if (source) source.close();
    source = null;
  }
  function connect() {
    disconnect();
    source = new EventSource("/events");
    source.addEventListener("open", () => {
      mark("live", "live");
      refresh(); // something may have changed while we were not connected
    });
    source.addEventListener("change", refresh);
    source.addEventListener("error", () => { // the built-in retry gives up after an HTTP error
      disconnect();
      mark("reconnecting", "down");
      retry = setTimeout(connect, 2000);
    });
  }
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      disconnect();
      mark("", "");
    } else {
      connect();
    }
  });
  if (!document.hidden) connect();
  setInterval(refresh, 30000); // in case a change was missed
})();
