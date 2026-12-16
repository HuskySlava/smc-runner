// Refresh the live parts of the page every few seconds. Forms are never
// live, so typing is never lost.
(function () {
  const live = () => document.querySelectorAll("[data-live][id]");
  if (!live().length) return;
  async function refresh() {
    if (document.hidden) return;
    try {
      const res = await fetch(location.href, { headers: { "X-Refresh": "1" } });
      if (!res.ok) return;
      const doc = new DOMParser().parseFromString(await res.text(), "text/html");
      live().forEach((el) => {
        const next = doc.getElementById(el.id);
        if (next && next.innerHTML !== el.innerHTML) el.innerHTML = next.innerHTML;
      });
      document.title = doc.title;
    } catch (e) { /* server restarting; try again next tick */ }
  }
  setInterval(refresh, 4000);
})();
