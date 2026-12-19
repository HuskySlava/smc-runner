// The gantt on the project page. The server puts the data on the page as JSON
// (see gantt.go); app.js refreshes it and fires "smc:refresh". Titles, reasons
// and Jira texts come from outside, so everything is set as text, never as HTML.
(function () {
  const MIN = 60000;
  const NOW_AT = 76; // % of the track before "now"; the rest shows current state and what's next
  const ZOOM_KEY = "smc-gantt-zoom";
  const ZOOMS = ["60", "360", "1440", "0"]; // minutes; 0 = all
  const STROKE = { fill: "none", stroke: "currentColor" };
  const ICONS = { // colour, then the shapes in a 16x16 box
    done: ["var(--ok)", ["path", { ...STROKE, d: "M3 8.5l3.2 3.2L13 5", "stroke-width": 2 }]],
    run: ["var(--p-code)", ["path", { d: "M5 3l8 5-8 5z", fill: "currentColor" }]],
    bad: ["var(--bad)", ["path", { ...STROKE, d: "M8 2l6.5 12h-13z", "stroke-width": 1.6 }],
      ["path", { ...STROKE, d: "M8 6.5v3.5M8 11.6v1.2", "stroke-width": 1.6 }]],
    you: ["var(--you)", ["circle", { cx: 8, cy: 5, r: 2.8, fill: "currentColor" }],
      ["path", { d: "M2.5 14c.6-3.4 2.7-5 5.5-5s4.9 1.6 5.5 5z", fill: "currentColor" }]],
    wait: ["var(--muted)", ["path", { ...STROKE, d: "M5 3.5v9M11 3.5v9", "stroke-width": 2.4 }]],
    new: ["var(--muted)", ["circle", { ...STROKE, cx: 8, cy: 8, r: 5, "stroke-width": 1.5, "stroke-dasharray": "2.5 2" }]],
    cancelled: ["var(--muted)", ["path", { ...STROKE, d: "M4 4l8 8M12 4l-8 8", "stroke-width": 2 }]],
  };

  const byId = (id) => document.getElementById(id);
  const g = byId("g"), scroller = g.parentNode, tip = byId("tip");

  let zoom = "360";
  try {
    const saved = localStorage.getItem(ZOOM_KEY);
    if (ZOOMS.includes(saved)) zoom = saved;
  } catch (e) { /* storage is blocked: use the default */ }

  let data;
  let now; // the server's time in data, plus the time since we got it
  let gotAt; // when we got data, by this browser's clock
  const pad = (n) => String(n).padStart(2, "0");
  const clock = (t) => { const d = new Date(t); return pad(d.getHours()) + ":" + pad(d.getMinutes()); };
  const day = (t) => new Date(t).toLocaleDateString([], { month: "short", day: "numeric" });
  const when = (t) => (new Date(t).toDateString() === new Date(now).toDateString() ? "" : day(t) + ", ") + clock(t);
  const dur = (t) => {
    if (t < MIN) return "<1m";
    const m = Math.round(t / MIN);
    return m < 60 ? m + "m" : Math.floor(m / 60) + "h" + (m % 60 ? " " + (m % 60) + "m" : "");
  };

  // ---- nodes ----

  // A redraw reuses the nodes of the last one, so it keeps the focus, the
  // scroll position, the hover and half-finished clicks.
  let nodes = new Map(), used = new Map();
  function node(key, make) {
    const n = nodes.get(key) || make();
    used.set(key, n);
    return n;
  }
  function el(tag, cls, text) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text) n.textContent = text;
    return n;
  }
  function svg(tag, attrs) {
    const n = document.createElementNS("http://www.w3.org/2000/svg", tag);
    for (const k in attrs) n.setAttribute(k, attrs[k]);
    return n;
  }
  function setText(n, text) {
    if (n.textContent !== text) n.textContent = text;
    return n;
  }
  // place makes list the children of parent. Stale nodes go first, so the
  // others don't have to move.
  function place(parent, list) {
    list = list.filter(Boolean);
    const keep = new Set(list);
    [...parent.childNodes].forEach((c) => { if (!keep.has(c)) c.remove(); });
    list.forEach((n, i) => {
      if (parent.childNodes[i] !== n) parent.insertBefore(n, parent.childNodes[i] || null);
    });
    return parent;
  }

  // ---- the left column ----

  function icon(t, key) {
    const [colour, ...shapes] = ICONS[t.icon];
    const n = node(key + "icon " + t.icon, () => {
      const s = svg("svg", { class: "ico", viewBox: "0 0 16 16", role: "img" });
      s.style.color = colour;
      shapes.forEach(([tag, attrs]) => s.append(svg(tag, attrs)));
      return s;
    });
    n.setAttribute("aria-label", t.iconLabel);
    return n;
  }

  // ext is a link to another site, or plain text if there is no address.
  function ext(key, text, url, title) {
    const n = node(key + (url ? " a" : " span"), () => el(url ? "a" : "span"));
    if (url) {
      n.href = url;
      n.target = "_blank";
      n.rel = "noopener";
      n.title = title;
    }
    return setText(n, text + (url ? " ↗" : ""));
  }

  function nameCell(t, key) {
    const title = node(key + "title", () => place(el("a", "t"), [el("b"), document.createTextNode("")]));
    title.href = t.url;
    title.title = t.id + " " + t.title;
    setText(title.firstChild, t.id);
    setText(title.lastChild, " " + t.title);

    const part = (name) => node(key + name, () => el("span"));
    const meta = [setText(part("repo"), t.repo)];
    if (t.jira) {
      const status = node(key + "jira status", () => document.createTextNode(""));
      setText(status, t.jira.status ? " " + t.jira.status : "");
      meta.push(place(part("jira"), [ext(key + "jira link", t.jira.key, t.jira.url, "Open in Jira"), status]));
    }
    if (t.pr) meta.push(place(part("pr"), [ext(key + "pr link", "PR #" + t.pr.number, t.pr.url, "Open the PR")]));
    if (!t.jira && t.after) meta.push(setText(part("after"), "after " + t.after));

    const line = (cls, text) => text && setText(node(key + cls, () => el("div", cls)), text);
    return place(node(key + "name", () => el("div", "name")), [
      icon(t, key), title,
      place(node(key + "meta", () => el("div", "meta")), meta),
      line("reason", t.reason), line("note", t.note),
    ]);
  }

  // ---- the track ----

  const tips = new WeakMap(); // bar → [title, times]

  function track(t, key, view) {
    const list = [];
    t.bars.forEach((b) => {
      const end = b.end || now;
      const left = Math.max(b.start, view.from), right = Math.min(end, now);
      if (right <= left) return;
      const n = node(key + "bar " + b.kind + " " + b.start, () => {
        const s = el("button");
        s.type = "button";
        return s;
      });
      const times = when(b.start) + " – " + (b.end ? when(b.end) : "now") + " · " + dur(end - b.start);
      tips.set(n, [b.text, times]);
      n.className = b.thin ? "seg thin" : "seg";
      n.setAttribute("aria-label", t.id + " " + b.text + ", " + times);
      n.style.background = b.kind === "wait" ? "var(--wait)" : "var(--p-" + b.kind + ")";
      n.style.left = view.x(left) + "%";
      n.style.width = view.x(right) - view.x(left) + "%";
      list.push(n);
    });
    if (t.merged && !list.length) {
      const at = t.mergedAt ? " " + day(t.mergedAt) + ", " + clock(t.mergedAt) : "";
      list.push(setText(node(key + "earlier", () => el("span", "earlier")), "← merged" + at));
    }
    if (t.live) list.push(liveLabel(t.live, t.blocks, key));
    if (t.next) {
      const n = setText(node(key + "next", () => el("span", "next")), t.next.text);
      const w = (100 - NOW_AT) / 2;
      const left = NOW_AT + (w * t.next.step) / Math.max(1, view.maxStep);
      n.title = t.next.text;
      n.style.left = "calc(" + left + "% + 8px)";
      n.style.width = "calc(" + (t.next.step ? w : w * 1.25) + "% - 14px)";
      list.push(n);
    }
    return place(node(key + "track", () => el("div", "track")), list);
  }

  function liveLabel(live, blocks, key) {
    const n = node(key + "live", () => el("span"));
    const time = (blocks ? " · blocks " + blocks : "") + (live.since ? " · " + dur(now - live.since) : "");
    n.className = "live " + live.style;
    n.title = live.text + time;
    n.style.left = NOW_AT + "%";
    const dot = live.kind && node(key + "dot", () => el("i", "dot"));
    if (dot) dot.style.background = "var(--p-" + live.kind + ")";
    return place(n, [
      dot,
      setText(node(key + "live text", () => el("span", "what")), live.text),
      time && setText(node(key + "live time", () => el("span", "time")), time),
    ]);
  }

  // ---- grid lines, off bands and the now line ----

  function overlay(view) {
    const list = [];
    const add = (cls, left, text) => {
      const n = el("div", cls);
      if (left !== null) n.style.left = left + "%";
      if (text) n.append(el("b", "", text));
      list.push(n);
      return n;
    };
    data.off.forEach((o) => {
      const left = view.x(Math.max(o.start, view.from)), width = view.x(Math.min(o.end || now, now)) - left;
      if (width <= 0) return;
      const n = add("offband", left);
      n.style.width = width + "%";
      if (width > 12) n.append(el("span", "", "smc was off"));
    });
    const range = (now - view.from) / MIN;
    const step = range <= 70 ? 10 : range <= 400 ? 60 : range <= 1800 ? 240 : 1440 * Math.ceil(range / 1440 / 8);
    const d = new Date(view.from);
    // Local dates, so the lines stay on round times when the clocks change.
    for (let i = 0, last = 0; ; i++) {
      const t = new Date(d.getFullYear(), d.getMonth(), d.getDate(), 0, i * step).getTime();
      if (t >= now) break;
      if (t < view.from || t === last) continue;
      last = t;
      const p = view.x(t);
      const label = p > 2 && p < NOW_AT - 4;
      add("tick", p, label && ((i * step) % 1440 ? clock(t) : day(t)));
    }
    add("now", NOW_AT, "now");
    add("upnext", null).textContent = "up next";
    return place(node("over", () => el("div", "over")), list);
  }

  // ---- dependencies of the task under the pointer or with the focus ----

  let view; // of the last draw
  let hovered = null, focused = null; // task ids; hover wins
  let pointer = null; // where it was last, while it is over the gantt

  const find = (id) => data.tasks.find((t) => t.id === id);
  const rowID = (n) => { const row = n && n.closest("[data-task]"); return row && g.contains(row) ? row.dataset.task : null; };
  // Not after a click: its arrows would stay when the pointer leaves.
  const focusID = () => { const n = document.activeElement; return n && n.matches(":focus-visible") ? rowID(n) : null; };

  // links returns the active task and its direct dependencies, as [from, to].
  function links() {
    const t = find(hovered) || find(focused);
    if (!t) return null;
    const pairs = t.deps.map((id) => [find(id), t]);
    data.tasks.forEach((other) => { if (other.deps.includes(t.id)) pairs.push([t, other]); });
    return { task: t, pairs };
  }

  // The classes are set in one go: without the fade for a moment, it would run again.
  function rowClass(t, active) {
    let cls = t.cancelled ? "g-row cancelled" : "g-row";
    if (active) cls += active.task === t ? " on" : active.pairs.some((p) => p.includes(t)) ? " linked" : " faded";
    return cls;
  }

  function mark() {
    const active = links();
    data.tasks.forEach((t) => { nodes.get(JSON.stringify(t.id) + " row").className = rowClass(t, active); });
    drawArrows();
  }

  // ends says where a task's arrows start and end, in px from the left of the
  // track. out: the end is at the edge, as its bar started before the range.
  function ends(t, width) {
    const px = (time) => Math.max(0, (view.x(time) / 100) * width);
    const key = JSON.stringify(t.id) + " ", row = nodes.get(key + "row"), box = nodes.get(key + "next");
    const r = { top: row.offsetTop, bottom: row.offsetTop + row.offsetHeight, y: row.offsetTop + row.offsetHeight / 2, out: false };
    const last = t.bars[t.bars.length - 1];
    if (box) {
      r.end = box.offsetLeft;
      r.start = r.end + box.offsetWidth;
    } else if (last) {
      const first = (t.bars.find((b) => b.kind === "code") || last).start;
      r.end = px(first);
      r.out = first < view.from;
      r.start = px(last.end || now);
    } else { // only a label: after the now line, or for a merged task at the left edge
      r.start = t.merged ? 0 : px(now);
      r.end = t.merged ? 0 : r.start + 8;
      r.out = t.merged;
    }
    return r;
  }

  // route returns an arrow's points. It goes up or down where both rows are
  // empty: right after the now line for a box, else just before the bar.
  function route(a, b, width) {
    const nowX = (NOW_AT / 100) * width;
    if (b.out) { // to the edge, pointing at what is further left
      const x = a.start + 10;
      return [[a.start, a.y], [x, a.y], [x, b.y], [0, b.y]];
    }
    const x = b.end > nowX ? Math.max(a.start, nowX) + 3 : b.end - 9;
    if (x >= a.start && x <= b.end - 4) return [[a.start, a.y], [x, a.y], [x, b.y], [b.end, b.y]];
    // The end is left of the start: go back along the line between the rows.
    const right = a.start + 6, left = Math.max(0, b.end - 9), gap = b.y > a.y ? b.top : b.bottom;
    return [[a.start, a.y], [right, a.y], [right, gap], [left, gap], [left, b.y], [b.end, b.y]];
  }

  function drawArrows() {
    const layer = nodes.get("arrows"), active = links();
    const width = layer.getBoundingClientRect().width;
    const shapes = [];
    if (active && width) {
      active.pairs.forEach(([from, to]) => {
        const points = route(ends(from, width), ends(to, width), width);
        const [x, y] = points[points.length - 1], back = x < points[points.length - 2][0] ? 5 : -5;
        shapes.push(svg("polyline", { points: points.join(" ") }));
        shapes.push(svg("polygon", { points: [[x, y], [x + back, y - 4], [x + back, y + 4]].join(" ") }));
      });
    }
    place(layer, shapes);
  }

  function setActive(hover, focus) {
    if (hover === hovered && focus === focused) return;
    hovered = hover;
    focused = focus;
    mark();
  }
  // g stays when its rows are redrawn, so these keep working.
  ["pointerover", "pointermove"].forEach((type) => g.addEventListener(type, (ev) => {
    pointer = [ev.clientX, ev.clientY];
    setActive(rowID(ev.target), focused);
  }));
  g.addEventListener("pointerleave", () => {
    pointer = null;
    setActive(null, focused);
  });
  // A moment later: a redraw can take the focus away and give it back.
  const focusMoved = () => setTimeout(() => setActive(hovered, focusID()));
  g.addEventListener("focusin", focusMoved);
  g.addEventListener("focusout", focusMoved);

  // ---- draw ----

  let scrolled = false;

  function load() {
    data = JSON.parse(byId("gantt-data").textContent);
    now = data.now;
    gotAt = Date.now();
    draw();
  }

  function draw() {
    byId("gantt").hidden = !data.tasks.length;
    byId("gantt-empty").hidden = !!data.tasks.length;
    document.querySelectorAll("[data-z]").forEach((b) => b.setAttribute("aria-pressed", String(b.dataset.z === zoom)));

    let range = zoom * MIN;
    if (!range) {
      const starts = data.tasks.flatMap((t) => t.bars.map((b) => b.start));
      range = starts.length ? now - starts.reduce((a, b) => Math.min(a, b)) + 10 * MIN : 360 * MIN;
    }
    view = {
      from: now - range,
      x: (t) => (1 - (now - t) / range) * NOW_AT,
      maxStep: data.tasks.reduce((m, t) => Math.max(m, t.next ? t.next.step : 0), 0),
    };

    const focus = g.contains(document.activeElement) ? document.activeElement : null;
    const focusRow = focus && focus.closest("[data-task]");
    const active = links();
    used = new Map();
    const head = node("head", () => place(el("div", "g-row head"), [el("div", "name", "Task"), el("div")]));
    const rows = data.tasks.map((t) => {
      const key = JSON.stringify(t.id) + " ";
      const row = node(key + "row", () => el("div"));
      row.className = rowClass(t, active);
      row.dataset.task = t.id;
      return place(row, [nameCell(t, key), track(t, key, view)]);
    });
    place(g, [head, ...rows, overlay(view), node("arrows", () => svg("svg", { class: "arrows", "aria-hidden": "true" }))]);
    nodes = used;

    if (focus && document.activeElement !== focus) { // it moved or disappeared
      const to = focus.isConnected ? focus : nodes.get(JSON.stringify(focusRow.dataset.task) + " title");
      if (to) to.focus({ preventScroll: true });
    }
    // Now, not at the next event: the arrows must not be gone in between. The
    // rows may have moved under the pointer.
    hovered = pointer && rowID(document.elementFromPoint(...pointer));
    focused = focusID();
    mark();
    if (tipFor) {
      if (tipFor.isConnected) fillTip();
      else hideTip();
    }
    if (!scrolled && data.tasks.length) {
      scrolled = true;
      scroller.scrollLeft = scroller.scrollWidth; // small screens start at "now"
    }
  }

  // ---- tooltip ----

  let tipFor = null;
  function fillTip() {
    const [title, times] = tips.get(tipFor);
    place(tip, [el("b", "", title), el("span", "", times)]);
  }
  function showTip(bar, x, y) {
    tipFor = bar;
    fillTip();
    tip.style.display = "block";
    tip.style.left = Math.max(8, Math.min(x + 12, innerWidth - tip.offsetWidth - 8)) + "px";
    tip.style.top = (y + 18 + tip.offsetHeight > innerHeight ? y - tip.offsetHeight - 10 : y + 18) + "px";
  }
  function hideTip() {
    tipFor = null;
    tip.style.display = "none";
  }
  document.addEventListener("mousemove", (ev) => {
    const bar = ev.target.closest(".seg");
    if (bar) showTip(bar, ev.clientX, ev.clientY);
    else if (tipFor) hideTip();
  });
  document.addEventListener("focusin", (ev) => {
    const bar = ev.target.closest(".seg");
    if (!bar) return hideTip();
    const r = bar.getBoundingClientRect();
    showTip(bar, r.left, r.bottom - 12);
  });
  g.addEventListener("focusout", hideTip);

  document.addEventListener("click", (ev) => {
    const b = ev.target.closest("[data-z]");
    if (!b) return;
    zoom = b.dataset.z;
    try { localStorage.setItem(ZOOM_KEY, zoom); } catch (e) { /* not remembered */ }
    draw();
  });
  document.addEventListener("smc:refresh", load);
  load();
  new ResizeObserver(drawArrows).observe(g); // they are in px, unlike the bars

  // Times and open bars grow by themselves, but only while we are connected:
  // otherwise we don't know that the work goes on.
  setInterval(() => {
    if (document.hidden || byId("conn").dataset.state !== "live") return;
    now = data.now + Math.max(0, Date.now() - gotAt);
    draw();
  }, 5000);
})();
