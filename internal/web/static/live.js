// What Claude is doing right now, on the task page. The server sends the
// section as escaped HTML (see live.go); the log has no times, so a new line
// gets the time it is first seen here.
(function () {
  const box = document.getElementById("now");
  if (!box) return;
  const KEEP = 50; // lines, as many as the server sends
  const conn = document.getElementById("conn");

  // Each gap is a stretch in which we saw nothing: a hidden tab, a lost
  // connection. Lines in the first answer after one get no time.
  let gaps = document.hidden ? 1 : 0, known = 0;

  function clock() {
    const d = new Date(), pad = (n) => String(n).padStart(2, "0");
    return pad(d.getHours()) + ":" + pad(d.getMinutes());
  }
  // isAfter compares two lines by their place in the log.
  function isAfter(a, b) {
    const [offA, idxA] = a.dataset.key.split(".").map(Number);
    const [offB, idxB] = b.dataset.key.split(".").map(Number);
    return offA > offB || (offA === offB && idxA > idxB);
  }
  function toBottom() {
    const list = document.getElementById("now-lines");
    if (list) list.scrollTop = list.scrollHeight;
  }

  function show(html, stamp) {
    const doc = new DOMParser().parseFromString(html, "text/html");
    const list = document.getElementById("now-lines"), next = doc.getElementById("now-lines");
    if (!next) {
      box.replaceChildren();
      box.hidden = true;
      return;
    }
    const same = list && list.dataset.file === next.dataset.file;
    const last = same && list.lastElementChild;
    const lines = [...next.children].filter((li) => !last || isAfter(li, last));
    if (stamp) lines.forEach((li) => { li.querySelector("time").textContent = clock(); });
    if (!same) { // another step
      box.replaceChildren(...doc.body.childNodes);
      box.hidden = false;
      toBottom();
      return;
    }
    document.getElementById("now-dur").textContent = doc.getElementById("now-dur").textContent;
    const atBottom = list.scrollHeight - list.scrollTop - list.clientHeight < 5;
    list.append(...lines);
    if (!atBottom) return; // the user is reading: keep the text still
    while (list.children.length > KEEP) list.firstElementChild.remove();
    toBottom();
  }

  // One request at a time. A refresh during one may have come too late for it,
  // so one more follows.
  let timer = 0, busy = false, again = false;
  async function poll() {
    clearTimeout(timer);
    if (document.hidden) return;
    if (busy) {
      again = true;
      return;
    }
    busy = true;
    let running = true;
    const asked = gaps;
    try {
      const res = await fetch(box.dataset.url, { signal: AbortSignal.timeout(10000) });
      if (!res.ok && res.status !== 404) throw new Error(res.status);
      const html = res.status === 200 ? await res.text() : "";
      show(html, gaps === known);
      known = asked;
      running = html !== "";
    } catch (e) { // server restarting; keep the lines and try again
      gaps++;
    }
    busy = false;
    if (again) {
      again = false;
      poll();
    } else if (running && !document.hidden) {
      timer = setTimeout(poll, 2000);
    }
  }

  document.addEventListener("visibilitychange", () => {
    if (document.hidden) {
      gaps++;
      clearTimeout(timer);
    } else {
      poll();
    }
  });
  new MutationObserver((changes) => {
    if (conn.dataset.state === "down" && changes.some((c) => c.oldValue !== "down")) gaps++;
  }).observe(conn, { attributeFilter: ["data-state"], attributeOldValue: true });
  document.addEventListener("smc:refresh", poll); // a step may have started or ended
  toBottom();
  poll();
})();
