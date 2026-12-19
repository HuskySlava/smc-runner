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

// Refresh the live parts of the page every few seconds. Forms are never
// live, so typing is never lost. When the task reaches or leaves a gate,
// reload so the right form shows (unless the user is typing).
(function () {
  const live = () => document.querySelectorAll("[data-live][id]");
  if (!live().length) return;
  async function refresh() {
    if (document.hidden) return;
    try {
      const res = await fetch(location.href, { headers: { "X-Refresh": "1" } });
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
    } catch (e) { /* server restarting; try again next tick */ }
  }
  setInterval(refresh, 4000);
})();
