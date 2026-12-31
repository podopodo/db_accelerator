(() => {
  "use strict";

  const byId = (id) => document.getElementById(id);
  const svgSpace = document.querySelector("svg").namespaceURI;
  const refreshEvery = 2000;
  const rowsShown = 200;
  const views = ["overview", "statements", "clients", "events", "setup"];

  const state = {
    signedIn: false,
    needsToken: false,
    route: "overview",
    window: "5m",
    status: null,
    config: null,
    series: null,
    statements: null,
    sessions: null,
    events: null,
    statementSort: { key: "total_ms", down: true },
    clientState: "all",
    clientRows: rowsShown,
    eventLevel: "all",
    connectTab: "laravel",
    failedSince: null,
  };

  // ---------------------------------------------------------------- helpers

  // tags: console_ui
  const h = (name, attributes = {}, ...children) => fill(document.createElement(name), attributes, children);
  // tags: console_ui, console_charts
  const s = (name, attributes = {}, ...children) => fill(document.createElementNS(svgSpace, name), attributes, children);
  // tags: console_ui
  function fill(node, attributes, children) {
    for (const [key, value] of Object.entries(attributes)) {
      if (value === undefined || value === null || value === false) continue;
      if (key === "text") node.textContent = value;
      else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
      else node.setAttribute(key, value === true ? "" : value);
    }
    node.append(...children.filter((child) => child !== null && child !== undefined && child !== false));
    return node;
  }
  // tags: console_ui
  const icon = (name) => s("svg", { "aria-hidden": "true" }, s("use", { href: `#i-${name}` }));
  // tags: console_ui
  const setText = (node, value) => { if (node.textContent !== value) node.textContent = value; };

  const whole = new Intl.NumberFormat("en");
  const compact = new Intl.NumberFormat("en", { notation: "compact", maximumFractionDigits: 1 });
  // tags: console_ui
  const count = (value) => (Math.abs(value) < 10000 ? whole.format(Math.round(value)) : compact.format(value));
  // tags: console_ui
  const few = (value) => (value === 0 ? "0" : value < 0.1 ? "<0.1" : value < 10 ? value.toFixed(1).replace(/\.0$/, "") : count(value));
  // tags: console_ui
  const plural = (value, one, many) => `${count(value)} ${value === 1 ? one : many}`;
  // tags: console_ui
  const percent = (share) => (share === 0 ? "0%" : share < 0.001 ? "<0.1%" : share < 0.1 ? `${(share * 100).toFixed(1)}%` : `${Math.round(share * 100)}%`);

  // tags: console_ui
  function duration(ms) {
    if (!ms) return "0 ms";
    if (ms < 0.1) return "<0.1 ms";
    if (ms < 10) return `${ms.toFixed(ms < 1 ? 2 : 1)} ms`;
    if (ms < 1000) return `${Math.round(ms)} ms`;
    if (ms < 60000) return `${(ms / 1000).toFixed(ms < 10000 ? 1 : 0)} s`;
    return span(ms / 1000);
  }

  // tags: console_ui
  function span(seconds) {
    const value = Math.max(0, Math.floor(seconds));
    if (value < 60) return `${value} s`;
    if (value < 3600) return `${Math.floor(value / 60)} min`;
    if (value < 86400) return `${Math.floor(value / 3600)} h ${Math.floor((value % 3600) / 60)} min`;
    return `${Math.floor(value / 86400)} d ${Math.floor((value % 86400) / 3600)} h`;
  }

  // tags: console_ui
  function bytes(value) {
    const units = ["B", "KB", "MB", "GB", "TB"];
    let index = 0;
    while (value >= 1024 && index < units.length - 1) { value /= 1024; index += 1; }
    return `${value < 10 && index > 0 ? value.toFixed(1) : Math.round(value)} ${units[index]}`;
  }

  const clockFormat = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  const shortClockFormat = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
  const dateFormat = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
  // tags: console_ui
  const clock = (value) => clockFormat.format(new Date(value));
  // tags: console_ui
  const moment = (value) => {
    const date = new Date(value);
    return date.toDateString() === new Date().toDateString() ? clock(date) : dateFormat.format(date);
  };
  // tags: console_ui
  const words = (name) => name.replaceAll("_", " ");

  // reconcile updates a list in place, so focus and hover survive a refresh.
  // With steady, rows do not move while someone points at or uses the list.
  // tags: console_ui
  function reconcile(parent, items, keyOf, create, update, steady = false) {
    const known = new Map(Array.from(parent.children, (node) => [node.dataset.key, node]));
    if (steady && (parent.matches(":hover") || parent.contains(document.activeElement))) {
      const places = new Map(Array.from(known.keys(), (key, index) => [key, index]));
      const place = (item) => places.get(String(keyOf(item))) ?? Infinity;
      items = [...items].sort((a, b) => (place(a) === place(b) ? 0 : place(a) - place(b)));
    }
    let position = parent.firstElementChild;
    for (const item of items) {
      const key = String(keyOf(item));
      let node = known.get(key);
      if (node) known.delete(key);
      else { node = create(item); node.dataset.key = key; }
      update(node, item);
      if (node === position) position = position.nextElementSibling;
      else parent.insertBefore(node, position);
    }
    for (const node of known.values()) node.remove();
  }

  // tags: console_ui
  function toast(message) {
    byId("toast").textContent = message;
    byId("toast").classList.add("is-shown");
    clearTimeout(toast.timer);
    toast.timer = setTimeout(() => byId("toast").classList.remove("is-shown"), 2600);
  }

  // The clipboard API needs HTTPS or localhost; the fallback works anywhere.
  // tags: console_ui
  async function copy(value, what) {
    try {
      if (navigator.clipboard) await navigator.clipboard.writeText(value);
      else {
        const area = h("textarea", { class: "visually-hidden", readonly: true });
        area.value = value;
        (document.querySelector("dialog[open]") || document.body).append(area);
        area.select();
        const copied = document.execCommand("copy");
        area.remove();
        if (!copied) throw new Error("copy refused");
      }
      toast(`${what} copied`);
    } catch {
      toast(`Could not copy. Select the text and copy it yourself.`);
    }
  }

  // ------------------------------------------------------------- connection

  class SignedOut extends Error {}

  // tags: console_ui, admin_api
  async function api(path, options = {}) {
    const response = await fetch(path, { ...options, headers: { "X-DBA-Console": "1", ...options.headers }, signal: AbortSignal.timeout(10000) });
    if (response.status === 401 && path !== "/api/v1/session") {
      showLogin();
      throw new SignedOut();
    }
    const body = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(body.error || `The server answered ${response.status}.`);
    return body;
  }

  // tags: console_ui
  const pooled = () => state.status?.relay.mode === "protocol-pooled";

  // tags: console_ui, admin_api
  async function load() {
    state.status = await api("/api/v1/status");
    const jobs = [];
    const get = (path, key) => jobs.push(api(path).then((value) => { state[key] = value; }));
    if (state.route === "setup" || !state.config) get("/api/v1/config", "config");
    if (pooled()) {
      if (state.route === "overview") get(`/api/v1/series?window=${state.window}`, "series");
      if (["overview", "statements"].includes(state.route)) get("/api/v1/statements", "statements");
      if (["overview", "events"].includes(state.route)) get("/api/v1/events", "events");
      if (state.route === "clients") get("/api/v1/sessions", "sessions");
    }
    await Promise.all(jobs);
  }

  let timer = null;
  let running = null;
  let again = false;

  // refresh loads and draws once and then plans the next round. A call during a
  // running refresh repeats it, because the route may have changed.
  // tags: console_ui
  function refresh() {
    clearTimeout(timer);
    if (running) { again = true; return running; }
    running = (async () => {
      do {
        again = false;
        try {
          await load();
          state.failedSince = null;
        } catch (error) {
          if (error instanceof SignedOut) return;
          state.failedSince ||= state.status ? new Date(state.status.observed_at) : new Date();
        }
        if (state.signedIn) render();
      } while (again && state.signedIn);
    })().finally(() => {
      running = null;
      if (state.signedIn && !document.hidden) timer = setTimeout(refresh, refreshEvery);
    });
    return running;
  }

  // tags: console_ui, auth
  function showLogin() {
    state.signedIn = false;
    clearTimeout(timer);
    for (const dialog of document.querySelectorAll("dialog[open]")) dialog.close();
    byId("app").hidden = true;
    byId("login").hidden = false;
    byId("login-token").focus();
  }

  // tags: console_ui, auth
  function showApp() {
    state.signedIn = true;
    byId("login").hidden = true;
    byId("app").hidden = false;
    byId("sign-out").hidden = !state.needsToken;
    refresh();
  }

  // tags: console_ui, auth
  async function start() {
    try {
      const session = await api("/api/v1/session");
      state.needsToken = session.required;
      if (session.authenticated) showApp();
      else showLogin();
    } catch {
      setTimeout(start, refreshEvery);
    }
  }

  // tags: console_ui, auth
  async function signIn(event) {
    event.preventDefault();
    const field = byId("login-token");
    const button = byId("login-submit");
    button.disabled = true;
    byId("login-error").textContent = "";
    try {
      await api("/api/v1/session", { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ token: field.value }) });
      field.value = "";
      showApp();
    } catch (error) {
      const problems = { "invalid admin token": "This token is not correct.", "too many login attempts": "Too many attempts. Try again in a minute." };
      byId("login-error").textContent = problems[error.message] || "The accelerator does not answer. Check that it runs.";
      field.select();
    } finally {
      button.disabled = false;
    }
  }

  // tags: console_ui, auth
  async function signOut() {
    await api("/api/v1/session", { method: "DELETE" }).catch(() => {});
    showLogin();
  }

  // ----------------------------------------------------------------- charts

  // tags: console_charts
  function niceTop(value) {
    if (value <= 0) return 1;
    const power = 10 ** Math.floor(Math.log10(value));
    return [1, 2, 4, 6, 8, 10].find((step) => step * power >= value * 0.999) * power;
  }

  const chartHeight = 132;
  const charts = [];
  let hovered = null;

  // A chart shows one or two series over the shared time range. Its legend
  // doubles as the readout: latest values normally, the pointed-at ones on hover.
  // tags: console_charts
  class Chart {
    constructor(options) {
      this.options = options;
      this.legend = h("ul", { class: "legend" });
      this.value = h("strong");
      this.note = h("span");
      this.svg = s("svg", { class: "plot", tabindex: "0", role: "img" });
      this.root = h("figure", { class: "chart" },
        h("figcaption", {}, h("h3", { text: options.title }), h("p", { class: "figure" }, this.value, this.note)),
        this.svg, this.legend);
      this.svg.addEventListener("pointermove", (event) => this.point(event));
      this.svg.addEventListener("pointerdown", (event) => this.point(event));
      this.svg.addEventListener("pointerleave", () => hover(null));
      this.svg.addEventListener("blur", () => hover(null));
      this.svg.addEventListener("keydown", (event) => this.key(event));
      new ResizeObserver(() => this.draw()).observe(this.svg);
    }

    point(event) {
      if (!this.points?.length) return;
      const box = this.svg.getBoundingClientRect();
      hover(Math.round(((event.clientX - box.left) / box.width) * (this.points.length - 1)));
    }

    key(event) {
      const last = (this.points?.length || 0) - 1;
      const from = hovered ?? last + 1;
      const target = { ArrowLeft: from - 1, ArrowRight: from + 1, Home: 0, End: last, Escape: null }[event.key];
      if (target === undefined || last < 0) return;
      event.preventDefault();
      hover(target);
    }

    update(points, summary) {
      // Without statements there is no time to show, which is not the same as 0 ms.
      this.points = this.options.needsStatements ? points.map((point) => (point?.statements ? point : null)) : points;
      this.series = this.options.series.filter((one) => !one.onlyIfAny || points.some((point) => point && one.of(point) > 0));
      const [value, note] = this.options.headline(summary);
      setText(this.value, value);
      setText(this.note, note);
      this.svg.setAttribute("aria-label", `${this.options.title}: ${value} ${note}. Use the arrow keys to read single points.`);
      this.draw();
    }

    draw() {
      const width = Math.round(this.svg.clientWidth);
      if (!this.points || width === 0) return;
      const { reference, format } = this.options;
      const limit = reference?.();
      const values = this.points.flatMap((point) => (point ? this.series.map((one) => one.of(point)) : []));
      const top = Math.max(limit || 0, niceTop(Math.max(0, ...values)));
      const bottom = chartHeight - 20;
      const x = (index) => 1 + (index / Math.max(1, this.points.length - 1)) * (width - 6);
      const y = (value) => bottom - (value / top) * (bottom - 18);
      this.x = x;
      this.y = y;
      const nodes = [];
      for (const share of [0, 0.5, 1]) {
        const line = y(top * share);
        nodes.push(s("line", { class: "grid", x1: 0, x2: width, y1: line, y2: line }));
        if (share > 0 && !(limit && share === 1)) nodes.push(s("text", { class: "tick", x: 0, y: line - 4, text: format(top * share) }));
      }
      if (limit) {
        nodes.push(s("line", { class: "reference", x1: 0, x2: width, y1: y(limit), y2: y(limit) }));
        nodes.push(s("text", { class: "tick", x: 0, y: y(limit) - 4, text: `limit ${format(limit)}` }));
      }
      const last = this.points.length - 1;
      [0, Math.round(last / 2), last].forEach((index, order) => {
        const point = state.series.points[index];
        nodes.push(s("text", { class: "tick", x: order === 0 ? 0 : order === 1 ? x(index) : width, y: chartHeight - 4, "text-anchor": ["start", "middle", "end"][order], text: order === 2 ? "now" : shortClockFormat.format(new Date(point.time)) }));
      });
      for (const one of this.series) {
        const runs = []; // points without a gap between them
        this.points.forEach((point, index) => {
          if (!point) return;
          if (!this.points[index - 1]) runs.push([]);
          runs.at(-1).push([x(index).toFixed(1), y(one.of(point)).toFixed(1)]);
        });
        if (!runs.length) continue;
        // A run of one point becomes a short dash, so that it can be seen.
        const path = runs.map((run) => run.length === 1 ? `M${run[0][0] - 3},${run[0][1]}h6` : `M${run.join("L")}`).join("");
        if (this.series.length === 1 || one.area) {
          const area = runs.map((run) => `M${run.join("L")}L${run.at(-1)[0]},${bottom}L${run[0][0]},${bottom}Z`).join("");
          nodes.push(s("path", { class: `area ${one.tone}`, d: area }));
        }
        nodes.push(s("path", { class: `line ${one.tone}`, d: path }));
      }
      this.cursor = s("g", { class: "cursor" });
      nodes.push(this.cursor);
      this.svg.setAttribute("viewBox", `0 0 ${width} ${chartHeight}`);
      this.svg.replaceChildren(...nodes);
      this.mark();
    }

    // mark draws the crosshair and fills the readout.
    mark() {
      if (!this.points || !this.cursor) return;
      const index = hovered ?? this.points.length - 1;
      const point = this.points[index];
      this.cursor.replaceChildren();
      if (hovered !== null) this.cursor.append(s("line", { x1: this.x(index), x2: this.x(index), y1: 14, y2: chartHeight - 20 }));
      const items = this.series.map((one) => {
        if (point) this.cursor.append(s("circle", { class: one.tone, cx: this.x(index), cy: this.y(one.of(point)), r: 4 }));
        return h("li", {}, h("i", { class: `key ${one.tone}` }), h("b", { text: point ? this.options.format(one.of(point)) : "–" }), h("span", { text: one.label }));
      });
      items.push(h("li", { class: "when", text: hovered === null ? "now" : clock(state.series.points[index].time) }));
      this.legend.replaceChildren(...items);
    }
  }

  // tags: console_charts
  function hover(index) {
    const last = (state.series?.points.length || 0) - 1;
    hovered = index === null || last < 0 ? null : Math.min(Math.max(index, 0), last);
    for (const chart of charts) chart.mark();
  }

  // tags: console_charts
  function buildCharts() {
    charts.push(
      new Chart({
        title: "Statements per second",
        format: few,
        series: [
          { label: "finished", tone: "tone-main", of: (point) => point.per_second, area: true },
          { label: "failed", tone: "tone-bad", onlyIfAny: true, of: (point) => (point.statements ? (point.per_second * point.failed) / point.statements : 0) },
        ],
        headline: (sum) => [few(sum.per_second), sum.failed ? `on average, ${percent(sum.failed / sum.statements)} failed` : "on average, none failed"],
      }),
      new Chart({
        title: "Statement time",
        needsStatements: true,
        format: duration,
        series: [
          { label: "95% finish within", tone: "tone-main", of: (point) => point.p95_ms },
          { label: "half finish within", tone: "tone-quiet", of: (point) => point.p50_ms },
        ],
        headline: (sum) => (sum.statements ? [duration(sum.p95_ms), `for 95%, ${duration(sum.p99_ms)} for 99%`] : ["–", "no statements yet"]),
      }),
      new Chart({
        title: "Connections in use",
        format: few,
        reference: () => state.status.limits.upstream_connections,
        series: [
          { label: "in use", tone: "tone-main", of: (point) => point.in_use, area: true },
          { label: "held by one client", tone: "tone-held", of: (point) => point.held },
        ],
        headline: (sum) => [count(sum.in_use), `at the peak, ${plural(sum.clients, "client", "clients")}`],
      }),
      new Chart({
        title: "Longest wait for a connection",
        needsStatements: true,
        format: duration,
        series: [{ label: "longest wait", tone: "tone-main", of: (point) => point.wait_worst_ms }],
        headline: (sum) => (sum.statements ? [duration(sum.wait_worst_ms), `at worst, ${duration(sum.wait_mean_ms)} on average`] : ["–", "no statements yet"]),
      }),
    );
    byId("charts").append(...charts.map((chart) => chart.root));
  }

  // tags: console_charts
  function renderTraffic() {
    byId("traffic").hidden = !pooled();
    byId("traffic-off").hidden = pooled();
    byId("overview-lists").hidden = !pooled();
    if (!pooled() || !state.series) return;
    // Before the process started there is nothing to show, not zero traffic.
    const started = new Date(state.status.observed_at).getTime() - state.status.uptime_seconds * 1000;
    const step = state.series.step_seconds * 1000;
    const points = state.series.points.map((point) => (new Date(point.time).getTime() + step > started ? point : null));
    for (const chart of charts) chart.update(points, state.series.summary);
    if (byId("numbers").open) renderNumbers(points);
  }

  const numberColumns = [
    ["Time", (point) => clock(point.time)],
    ["Statements", (point) => count(point.statements)],
    ["Failed", (point) => count(point.failed)],
    ["Per second", (point) => few(point.per_second)],
    ["Half within", (point) => duration(point.p50_ms)],
    ["95% within", (point) => duration(point.p95_ms)],
    ["99% within", (point) => duration(point.p99_ms)],
    ["In use", (point) => count(point.in_use)],
    ["Held", (point) => count(point.held)],
    ["Longest wait", (point) => duration(point.wait_worst_ms)],
  ];

  // tags: console_charts
  function renderNumbers(points) {
    byId("numbers-head").replaceChildren(h("tr", {}, ...numberColumns.map(([label]) => h("th", { scope: "col", class: "num", text: label }))));
    byId("numbers-body").replaceChildren(...points.filter(Boolean).reverse().map((point) => h("tr", {}, ...numberColumns.map(([, show]) => h("td", { class: "num", text: show(point) })))));
  }

  // --------------------------------------------------------------- overview

  const levelWords = { ok: "Healthy", warning: "Needs attention", critical: "Not working", unknown: "Connecting" };

  // tags: console_ui
  function renderHealth() {
    const { pressure } = state.status;
    const stale = state.failedSince !== null;
    const level = stale ? "unknown" : pressure.level;
    byId("health").dataset.level = level;
    byId("health-icon").setAttribute("href", `#i-${level === "unknown" ? "info" : level}`);
    setText(byId("health-text"), stale ? "No answer" : levelWords[level]);
    byId("stale").hidden = !stale;
    if (stale) setText(byId("stale"), `The accelerator has not answered since ${clock(state.failedSince)}. You see the last known values.`);
    document.title = level === "ok" ? "Database Accelerator" : `${stale ? "No answer" : levelWords[level]} – Database Accelerator`;
    setText(byId("version"), state.status.build.version);
    byId("verdict").dataset.level = level;
    setText(byId("finding"), pressure.dominant_constraint);
    setText(byId("action"), pressure.safe_action);
    byId("culprits").hidden = level === "ok" || !state.status.relay.pinned_work;
  }

  // tags: console_ui
  const serverName = ({ vendor, version }) => (version ? `${vendor === "mariadb" ? "MariaDB" : "MySQL"} ${version.replace(/-MariaDB.*/i, "")}` : "Database");

  const mostLanes = 160;

  // tags: console_ui, connection_pool
  function renderLanes() {
    const { relay, limits } = state.status;
    const limit = pooled() ? limits.upstream_connections : relay.max_connections;
    const held = Math.min(relay.pinned_work, relay.database_links);
    const reasons = Object.entries(relay.held_reasons || {}).sort((a, b) => b[1] - a[1]).map(([name]) => holdReason(name));
    const parts = pooled() ? [
      ["running", relay.database_links - held, "running a statement"],
      ["held", held, held && reasons.length ? `held by one client: ${reasons.slice(0, 2).join(", ")}` : "held by one client"],
      ["free", relay.idle_database_links, "open and free"],
    ] : [["held", relay.active, "used by one client each"]];
    parts.push(["closed", Math.max(0, limit - parts.reduce((sum, part) => sum + part[1], 0)), "not opened"]);
    // With a very high limit one lane stands for several connections.
    const scale = Math.max(1, limit / mostLanes);
    const lanes = parts.flatMap(([kind, size]) => Array(size > 0 ? Math.max(1, Math.round(size / scale)) : 0).fill(kind));
    const holder = byId("lanes");
    while (holder.children.length > lanes.length) holder.lastElementChild.remove();
    while (holder.children.length < lanes.length) holder.append(h("i"));
    lanes.forEach((kind, index) => { if (holder.children[index].className !== kind) holder.children[index].className = kind; });
    holder.classList.toggle("is-dense", lanes.length > 48);
    const text = parts.map(([, size, label]) => `${count(size)} ${label}`).join(", ");
    holder.setAttribute("aria-label", `${count(limit)} database connections allowed: ${text}`);
    const items = parts.map(([kind, size, label]) => h("li", {}, h("i", { class: `lane-key ${kind}` }), h("b", { text: count(size) }), h("span", { text: label })));
    byId("lanes-legend").replaceChildren(...items);
    setText(byId("map-clients"), count(relay.active));
    setText(byId("map-clients-word"), relay.active === 1 ? "client" : "clients");
    setText(byId("map-waiting"), relay.waiting_work ? `${count(relay.waiting_work)} waiting for a connection` : pooled() ? "none waiting" : "");
    byId("map-waiting").classList.toggle("is-alarming", relay.waiting_work > 0);
    const { upstream } = state.status;
    const [product, version] = serverName(upstream.metadata).split(" ");
    setText(byId("map-database"), product);
    setText(byId("map-version"), version || "");
    setText(byId("map-answer"), { ok: `answers in ${duration(upstream.latency_ms)}`, error: "does not answer", disabled: "not configured" }[upstream.status] || "being checked");
    byId("map-answer").classList.toggle("is-alarming", upstream.status === "error");
  }

  // tags: console_ui, slow_queries
  function renderTop() {
    const top = (state.statements?.statements || []).slice(0, 5);
    if (top.length === 0) {
      byId("top").replaceChildren(h("li", { class: "empty", text: "No statement has run yet." }));
      return;
    }
    byId("top").querySelector(".empty")?.remove();
    reconcile(byId("top"), top, (one) => one.digest,
      (one) => h("li", {}, h("button", { class: "sql", type: "button", text: one.digest, onclick: () => openStatement(one.digest) }), h("span", { class: "share" }, h("i")), h("span", { class: "detail" })),
      (node, one) => {
        node.querySelector(".share i").style.width = `${Math.max(1, one.share * 100)}%`;
        setText(node.querySelector(".detail"), `${percent(one.share)} of all time, ${plural(one.count, "run", "runs")}, ${duration(one.mean_ms)} each`);
      });
  }

  // tags: console_ui, operations_log
  function drawEvents(list, events) {
    reconcile(list, events, (event) => event.id,
      (event) => h("li", { "data-level": event.level === "error" ? "critical" : event.level === "warning" ? "warning" : "info" },
        icon(event.level === "error" ? "critical" : event.level === "warning" ? "warning" : "info"),
        h("p", {}, h("span", { class: "visually-hidden", text: `${event.level}: ` }), event.message), h("time")),
      (node, event) => {
        const time = node.querySelector("time");
        time.dateTime = event.last_time;
        setText(time, event.count > 1 ? `${moment(event.last_time)}, ${count(event.count)} times` : moment(event.last_time));
      });
  }

  // ------------------------------------------------------------- statements

  const statementColumns = [
    { key: "digest", label: "Statement" },
    { key: "total_ms", label: "Share of time", num: true },
    { key: "count", label: "Runs", num: true, show: (one) => count(one.count) },
    { key: "mean_ms", label: "Average", num: true, show: (one) => duration(one.mean_ms) },
    { key: "p95_ms", label: "95% within", num: true, show: (one) => duration(one.p95_ms) },
    { key: "max_ms", label: "Slowest", num: true, show: (one) => duration(one.max_ms) },
    { key: "rows", label: "Rows per run", num: true, value: (one) => one.rows / one.count, show: (one) => few(one.rows / one.count) },
    { key: "failed", label: "Failed", num: true, show: (one) => count(one.failed) },
  ];

  // tags: console_ui, slow_queries
  function buildStatementHead() {
    byId("statements-head").append(h("tr", {}, ...statementColumns.map((column) => h("th", { scope: "col", class: column.num && "num", "data-key": column.key },
      h("button", { type: "button", text: column.label, onclick: () => {
        const { key, down } = state.statementSort;
        state.statementSort = { key: column.key, down: key === column.key ? !down : column.num === true };
        writeUrl();
        renderStatements();
      } })))));
  }

  // tags: console_ui, slow_queries
  function renderStatements(steady = false) {
    if (!state.statements) return emptyNote("statements", pooled() ? "Loading statements." : "Statements are measured only in pooled mode.");
    const { key, down } = state.statementSort;
    for (const head of byId("statements-head").querySelectorAll("th")) {
      if (head.dataset.key === key) head.setAttribute("aria-sort", down ? "descending" : "ascending");
      else head.removeAttribute("aria-sort");
    }
    const column = statementColumns.find((one) => one.key === key);
    const value = column.value || ((one) => one[key]);
    const wanted = byId("statements-filter").value.trim().toLowerCase();
    const all = state.statements.statements;
    const found = all.filter((one) => one.digest.toLowerCase().includes(wanted));
    found.sort((a, b) => (key === "digest" ? a.digest.localeCompare(b.digest) : value(a) - value(b)) * (down ? -1 : 1));
    setText(byId("statements-since"), `Since ${moment(state.statements.since)}. Values are replaced by ?, so equal statements are counted together.`);
    reconcile(byId("statements-body"), found, (one) => one.digest,
      (one) => h("tr", {}, ...statementColumns.map((cell) => {
        if (cell.key === "digest") return h("td", {}, h("button", { class: "sql", type: "button", text: one.digest, onclick: () => openStatement(one.digest) }));
        if (cell.key === "total_ms") return h("td", { class: "num", "data-label": cell.label }, h("span", { class: "share" }, h("i")), h("span", { class: "share-text" }));
        return h("td", { class: "num", "data-label": cell.label });
      })),
      (row, one) => statementColumns.forEach((cell, index) => {
        const node = row.children[index];
        if (cell.key === "total_ms") {
          node.querySelector(".share i").style.width = `${Math.max(1, one.share * 100)}%`;
          setText(node.lastElementChild, percent(one.share));
        } else if (cell.show) setText(node, cell.show(one));
        if (cell.key === "failed") node.classList.toggle("is-bad", one.failed > 0);
      }), steady);
    emptyNote("statements", found.length ? "" : all.length ? "No statement contains this text." : "No statement has run yet. Connect an application on the Setup page.");
  }

  // tags: console_ui
  function emptyNote(name, message) {
    const note = byId(`${name}-empty`);
    note.hidden = message === "";
    const table = note.parentElement.querySelector("table");
    if (table) table.hidden = message !== "";
    setText(note, message);
  }

  // tags: console_ui, slow_queries
  function openStatement(digest) {
    const one = state.statements.statements.find((candidate) => candidate.digest === digest);
    if (!one) return;
    byId("statement-sql").textContent = one.digest;
    drawFacts("statement-facts", [
      ["Kind", words(one.kind)],
      ["Share of all time", percent(one.share)],
      ["Runs", count(one.count)],
      ["Failed", count(one.failed)],
      ["Average", duration(one.mean_ms)],
      ["95% finish within", duration(one.p95_ms)],
      ["Slowest", duration(one.max_ms)],
      ["Rows per run", few(one.rows / one.count)],
      ["Last run", moment(one.last_seen)],
    ]);
    byId("statement-dialog").showModal();
  }

  // ---------------------------------------------------------------- clients

  const clientStates = [["all", "All"], ["running", "Running"], ["waiting", "Waiting"], ["holding", "Holding a connection"], ["idle", "Idle"]];
  // Clients that occupy a connection come first: they are why others wait.
  const stateOrder = { running: 0, holding: 0, waiting: 1, idle: 2 };
  const holdReasons = {
    transaction: "open transaction", table_lock: "locked tables", transaction_setting: "SET TRANSACTION", found_rows: "FOUND_ROWS()",
    user_variable: "user variable", temporary_table: "temporary table", user_lock: "GET_LOCK()", session_setting: "session setting",
    no_schema: "dropped its schema", stored_code: "stored procedure", sql_prepare: "PREPARE in SQL", handler: "HANDLER", connection_id: "CONNECTION_ID()",
  };
  // tags: console_ui, session_list
  const holdReason = (name) => holdReasons[name] || words(name);

  // tags: console_ui
  function drawChips(id, choices, current, counts, choose) {
    reconcile(byId(id), choices, ([key]) => key,
      ([key, label]) => h("button", { class: "chip", type: "button", onclick: () => choose(key) }, h("span", { text: label }), h("b")),
      (node, [key]) => {
        node.setAttribute("aria-pressed", String(key === current));
        setText(node.querySelector("b"), count(counts[key] || 0));
      });
  }

  // tags: console_ui, session_list
  function clientStateText(one, now) {
    const time = span((now - new Date(one.since)) / 1000);
    if (one.state === "holding") return `Holding a connection for ${time}: ${holdReason(one.holding)}`;
    if (one.state === "running") return `Running for ${time}`;
    if (one.state === "waiting") return `Waiting for ${time}`;
    return `Idle for ${time}`;
  }

  // tags: console_ui, session_list
  function renderClients(steady = false) {
    if (!state.sessions) return emptyNote("clients", pooled() ? "Loading clients." : "Clients are listed only in pooled mode.");
    const all = state.sessions.sessions;
    const now = new Date(state.sessions.observed_at);
    const counts = { all: all.length };
    for (const one of all) counts[one.state] = (counts[one.state] || 0) + 1;
    drawChips("clients-states", clientStates, state.clientState, counts, (key) => { state.clientState = key; state.clientRows = rowsShown; writeUrl(); renderClients(); });
    const wanted = byId("clients-filter").value.trim().toLowerCase();
    const found = all.filter((one) => (state.clientState === "all" || one.state === state.clientState)
      && (!wanted || [one.remote, one.program, one.schema, one.statement, String(one.id)].some((value) => value?.toLowerCase().includes(wanted))));
    found.sort((a, b) => stateOrder[a.state] - stateOrder[b.state] || new Date(a.since) - new Date(b.since));
    setText(byId("clients-count"), `${plural(all.length, "client is", "clients are")} connected. ${count(state.status.limits.logical_connections)} are allowed.`);
    reconcile(byId("clients-body"), found.slice(0, state.clientRows), (one) => one.id,
      (one) => h("tr", {},
        h("td", {}, h("code", { text: one.remote }), h("small", { text: one.program || "unnamed program" })),
        h("td", {}, h("span", { class: "state" }, h("i"), h("span"))),
        h("td", { "data-label": "Schema" }),
        h("td", {}, h("code", { class: "sql" })),
        h("td", { class: "num", "data-label": "Statements run" }),
        h("td", {}, state.sessions.can_disconnect && h("button", { class: "button button-small", type: "button", "aria-label": `Disconnect client ${one.remote}`, text: "Disconnect", onclick: () => askDisconnect(one) }))),
      (row, one) => {
        row.dataset.state = one.state;
        setText(row.querySelector(".state span"), clientStateText(one, now));
        setText(row.children[2], one.schema || "none");
        setText(row.querySelector(".sql"), one.statement || "nothing yet");
        setText(row.children[4], count(one.statements));
      }, steady);
    emptyNote("clients", found.length ? "" : all.length ? "No client matches." : "No client is connected. Connect an application on the Setup page.");
    const more = byId("clients-more");
    more.hidden = found.length <= state.clientRows;
    setText(more, `Show ${count(Math.min(rowsShown, found.length - state.clientRows))} more of ${count(found.length)}`);
  }

  // tags: console_ui, session_list
  function askDisconnect(client) {
    askDisconnect.client = client;
    byId("disconnect-text").textContent = `${client.remote} (${client.program || "unnamed program"}) loses its connection. The database cancels its running statement and rolls back its open transaction. The application may connect again at once.`;
    byId("disconnect-error").textContent = "";
    byId("disconnect-dialog").showModal();
  }

  // tags: console_ui, session_list
  async function disconnect() {
    const button = byId("disconnect-confirm");
    button.disabled = true;
    try {
      await api(`/api/v1/sessions/${askDisconnect.client.id}/disconnect`, { method: "POST" });
      byId("disconnect-dialog").close();
      toast(`Client ${askDisconnect.client.remote} disconnected`);
      refresh();
    } catch (error) {
      byId("disconnect-error").textContent = error.message === "this client is no longer connected" ? "This client has already left." : `Not disconnected: ${error.message}`;
    } finally {
      button.disabled = false;
    }
  }

  // ----------------------------------------------------------------- events

  // tags: console_ui, operations_log
  function renderEvents() {
    if (!state.events) return emptyNote("events", pooled() ? "Loading events." : "Events are recorded only in pooled mode.");
    const all = state.events.events;
    const counts = { all: all.length };
    for (const event of all) counts[event.level] = (counts[event.level] || 0) + 1;
    drawChips("events-levels", [["all", "All"], ["error", "Errors"], ["warning", "Warnings"], ["info", "Information"]], state.eventLevel, counts, (key) => { state.eventLevel = key; writeUrl(); renderEvents(); });
    const found = all.filter((event) => state.eventLevel === "all" || event.level === state.eventLevel);
    drawEvents(byId("events-list"), found);
    emptyNote("events", found.length ? "" : "Nothing of this kind has happened.");
  }

  // ------------------------------------------------------------------ setup

  // tags: console_ui
  function drawFacts(id, facts) {
    byId(id).replaceChildren(...facts.filter(([, value]) => value !== undefined && value !== "").map(([label, value, key]) =>
      h("div", {}, h("dt", {}, label, key && h("code", { text: key })), h("dd", { text: value }))));
  }

  // tags: console_ui
  function endpoint() {
    const address = state.config?.mysql_listen || "";
    const split = address.lastIndexOf(":");
    const host = address.slice(0, split).replace(/^\[|\]$/g, "");
    const everywhere = host === "" || host === "0.0.0.0" || host === "::";
    return { host: everywhere ? location.hostname : host, port: address.slice(split + 1), user: state.config?.client_user || "" };
  }

  const snippets = {
    laravel: ["Laravel", ({ host, port, user }) => `# .env\nDB_CONNECTION=mysql\nDB_HOST=${host}\nDB_PORT=${port}\nDB_DATABASE=your_database\nDB_USERNAME=${user}\nDB_PASSWORD=your_client_password`],
    wordpress: ["WordPress", ({ host, port, user }) => `// wp-config.php\ndefine( 'DB_HOST', '${host}:${port}' );\ndefine( 'DB_NAME', 'your_database' );\ndefine( 'DB_USER', '${user}' );\ndefine( 'DB_PASSWORD', 'your_client_password' );`],
    pdo: ["PHP PDO", ({ host, port, user }) => `$db = new PDO(\n  'mysql:host=${host};port=${port};dbname=your_database;charset=utf8mb4',\n  '${user}',\n  'your_client_password'\n);`],
    node: ["Node.js", ({ host, port, user }) => `import mysql from "mysql2/promise";\n\nconst pool = mysql.createPool({\n  host: "${host}",\n  port: ${port},\n  user: "${user}",\n  password: "your_client_password",\n  database: "your_database",\n});`],
    shell: ["Command line", ({ host, port, user }) => `mysql --host=${host} --port=${port} --user=${user} --password your_database`],
  };

  // tags: console_ui
  function renderConnect() {
    reconcile(byId("connect-tabs"), Object.entries(snippets), ([key]) => key,
      ([key, [label]]) => h("button", { type: "button", role: "tab", id: `tab-${key}`, "aria-controls": "connect-panel", text: label, onclick: () => { state.connectTab = key; renderConnect(); } }),
      (tab, [key]) => {
        const chosen = key === state.connectTab;
        tab.setAttribute("aria-selected", String(chosen));
        tab.tabIndex = chosen ? 0 : -1;
      });
    byId("connect-panel").setAttribute("aria-labelledby", `tab-${state.connectTab}`);
    setText(byId("connect-code"), snippets[state.connectTab][1](endpoint()));
  }

  // tags: console_ui
  function countFacts(id, values, label, none) {
    const entries = Object.entries(values || {}).sort((a, b) => b[1] - a[1]);
    drawFacts(id, entries.length ? entries.map(([name, value]) => [label(name), count(value)]) : [[none, "0"]]);
  }

  const refusalWords = {
    access_denied: "Wrong user or password", login_locked: "Login locked after wrong passwords", database_unavailable: "Database unavailable",
    queue_full: "Queue for connections was full", queue_timeout: "No connection became free in time", session_setting: "Setting not accepted by the database",
    multi_statement: "Several statements in one command", file_access: "File access", global_setting: "Global setting", unsafe_charset: "Unsafe character set",
    administrative: "Administrative statement", malformed: "Incomplete statement", unsupported_statement: "Unknown or misspelled statement",
    connection_state: "Needs the previous statement's connection", prepared_cursor: "Prepared statement cursor", prepared_limit: "Too many prepared statements", unknown_command: "Unknown protocol command",
  };

  // tags: console_ui
  function renderSetup() {
    if (!state.config) return;
    const { status, config } = state;
    const database = status.upstream;
    const found = database.metadata;
    renderConnect();
    setText(byId("server-checked"), database.status === "ok" ? `Checked every 5 seconds, last at ${clock(database.checked_at)}.` : database.status === "error" ? "Does not answer at the moment." : "Not checked yet.");
    drawFacts("server-facts", [
      ["Server", found.version ? serverName(found) : "unknown"],
      ["Address", config.upstream_address, "upstream.host"],
      ["Account", config.upstream_user, "upstream.user"],
      ["Default schema", config.upstream_database || "none", "upstream.database"],
      ["Encryption to the database", config.upstream_tls_mode, "upstream.tls_mode"],
      ["Answer time", database.status === "ok" ? duration(database.latency_ms) : undefined],
      ["Character set", found.character_set && `${found.character_set}, ${found.collation}`],
      ["Connections it allows", found.max_connections ? count(found.max_connections) : undefined],
      ["Isolation", found.transaction_isolation],
      ["Time zone", found.time_zone],
      ["SQL mode", found.sql_mode?.replaceAll(",", ", ")],
      ["Problem", database.error],
    ]);
    const never = (value) => (/^0+(ms|s|m|h)?$/.test(value) ? "none" : value);
    const limits = config.limits;
    drawFacts("limit-facts", [
      ["Database connections", count(limits.max_upstream_connections), "limits.max_upstream_connections"],
      ["Clients", count(limits.max_logical_connections), "limits.max_logical_connections"],
      ["Waiting statements", `${count(limits.max_queued_requests)}, ${bytes(limits.max_queued_bytes)}`, "limits.max_queued_requests"],
      ["Longest wait for a connection", limits.queue_timeout, "limits.queue_timeout"],
      ["Statement time limit", never(limits.statement_timeout), "limits.statement_timeout"],
      ["Idle client is closed after", limits.client_idle_timeout, "limits.client_idle_timeout"],
      ["Time to finish work at shutdown", config.shutdown_timeout, "server.shutdown_timeout"],
    ]);
    countFacts("held-facts", status.relay.pin_reasons, (name) => holdReason(name).replace(/^./, (letter) => letter.toUpperCase()), "No client has held a connection");
    countFacts("refused-facts", status.relay.rejection_reasons, (name) => refusalWords[name] || words(name), "Nothing was refused");
    renderBenchmark(status.benchmark);
    setText(byId("metrics-code"), `scrape_configs:\n  - job_name: database_accelerator\n    authorization:\n      credentials: your_admin_token\n    static_configs:\n      - targets: ["${location.host}"]`);
    drawFacts("build-facts", [
      ["Version", status.build.version],
      ["Commit", status.build.commit],
      ["Built", status.build.build_date === "unknown" ? "unknown" : dateFormat.format(new Date(status.build.build_date))],
      ["Go", status.build.go_version],
      ["Running for", span(status.uptime_seconds)],
      ["MySQL address", config.mysql_listen, "server.mysql_listen"],
      ["Encryption to clients", config.mysql_tls_mode, "server.mysql_tls_mode"],
      ["Client certificate expires", status.relay.client_tls_expires_at && dateFormat.format(new Date(status.relay.client_tls_expires_at))],
      ["Received from clients", bytes(status.relay.client_to_db_bytes)],
      ["Sent to clients", bytes(status.relay.db_to_client_bytes)],
      ["Answered without the database", count(status.relay.local_answers_total)],
      ["Statements cancelled", count(status.relay.cancelled_total)],
    ]);
  }

  // tags: console_ui, performance
  function renderBenchmark(benchmark) {
    const report = benchmark.report;
    byId("benchmark-table").hidden = !report;
    byId("benchmark-command").hidden = Boolean(report);
    if (!report) {
      setText(byId("benchmark-text"), "Compares a direct connection with the accelerator in a temporary schema on your database. Not run yet.");
      return;
    }
    const { workload, direct, accelerator } = report;
    setText(byId("benchmark-text"), `${dateFormat.format(new Date(report.completed_at))}: ${plural(workload.open_clients, "client", "clients")}, ${workload.active_concurrency} at a time, ${plural(workload.operations_per_path, "read", "reads")} each way.`);
    const rows = [
      ["Database connections", (path) => count(path.peak_database_connections)],
      ["Reads per second", (path) => count(path.throughput_per_second)],
      ["Half finish within", (path) => duration(path.p50_ms)],
      ["95% finish within", (path) => duration(path.p95_ms)],
      ["All clients connected after", (path) => duration(path.client_ready_ms)],
      ["Errors", (path) => count(path.errors)],
    ];
    byId("benchmark-body").replaceChildren(...rows.map(([label, show]) => h("tr", {}, h("th", { scope: "row", text: label }), h("td", { class: "num", text: show(direct) }), h("td", { class: "num", text: show(accelerator) }))));
  }

  // ---------------------------------------------------------------- palette

  // tags: console_ui
  function paletteChoices(wanted) {
    const go = (route) => () => { location.hash = route; };
    const { host, port } = endpoint();
    const choices = [
      ["Page", "Overview", go("overview")], ["Page", "Statements", go("statements")], ["Page", "Clients", go("clients")], ["Page", "Events", go("events")], ["Page", "Setup", go("setup")],
      ["Action", `Copy the MySQL address ${host}:${port}`, () => copy(`${host}:${port}`, "Address")],
      ["Action", "Switch between light and dark", switchTheme],
    ];
    if (state.needsToken) choices.push(["Action", "Sign out", signOut]);
    if (wanted) {
      for (const one of state.statements?.statements || []) choices.push(["Statement", one.digest, () => openStatement(one.digest)]);
      for (const one of state.sessions?.sessions || []) {
        choices.push(["Client", `${one.remote} ${one.program || ""} ${one.schema}`, () => { location.hash = `clients?${new URLSearchParams({ q: one.remote })}`; }]);
      }
    }
    return choices.filter(([, label]) => label.toLowerCase().includes(wanted)).slice(0, 12);
  }

  const palette = { choices: [], at: 0 };

  // tags: console_ui
  function renderPalette() {
    palette.choices = paletteChoices(byId("palette-input").value.trim().toLowerCase());
    palette.at = Math.min(palette.at, Math.max(0, palette.choices.length - 1));
    byId("palette-list").replaceChildren(...palette.choices.map(([kind, label], index) =>
      h("li", { role: "option", id: `choice-${index}`, "aria-selected": String(index === palette.at), onclick: () => runPalette(index), onpointermove: () => { if (palette.at !== index) { palette.at = index; markPalette(); } } }, h("span", { text: label }), h("small", { text: kind }))));
    if (palette.choices.length === 0) byId("palette-list").append(h("li", { class: "empty", text: "Nothing found." }));
    markPalette();
  }

  // tags: console_ui
  function markPalette() {
    Array.from(byId("palette-list").children).forEach((node, index) => { if (node.hasAttribute("role")) node.setAttribute("aria-selected", String(index === palette.at)); });
    byId("palette-input").setAttribute("aria-activedescendant", palette.choices.length ? `choice-${palette.at}` : "");
    byId(`choice-${palette.at}`)?.scrollIntoView({ block: "nearest" });
  }

  // tags: console_ui
  function runPalette(index) {
    const choice = palette.choices[index];
    if (!choice) return;
    byId("palette").close();
    choice[2]();
  }

  // tags: console_ui
  async function openPalette() {
    if (!state.signedIn || document.querySelector("dialog[open]")) return;
    byId("palette-input").value = "";
    palette.at = 0;
    renderPalette();
    byId("palette").showModal();
    if (!pooled()) return;
    const [statements, sessions] = await Promise.all([api("/api/v1/statements"), api("/api/v1/sessions")]).catch(() => [state.statements, state.sessions]);
    state.statements = statements;
    state.sessions = sessions;
    if (byId("palette").open) renderPalette();
  }

  // ------------------------------------------------------------------ frame

  // tags: console_ui
  function render() {
    if (!state.status) return;
    renderHealth();
    if (state.route === "overview") {
      renderLanes();
      renderTraffic();
      renderTop();
      drawEvents(byId("recent"), (state.events?.events || []).slice(0, 6));
    }
    if (state.route === "statements") renderStatements(true);
    if (state.route === "clients") renderClients(true);
    if (state.route === "events") renderEvents();
    if (state.route === "setup") renderSetup();
  }

  // The address holds the page and its filters, so a view can be bookmarked and
  // shared.
  // tags: console_ui
  function readUrl() {
    const [route, query] = location.hash.slice(1).split("?");
    const wanted = new URLSearchParams(query);
    const oneOf = (value, allowed, otherwise) => (allowed.includes(value) ? value : otherwise);
    state.route = oneOf(route, views, "overview");
    state.window = oneOf(wanted.get("range"), ["5m", "15m", "1h"], state.window);
    byId("window").querySelector(`[value="${state.window}"]`).checked = true;
    byId("statements-filter").value = state.route === "statements" ? wanted.get("q") || "" : "";
    byId("clients-filter").value = state.route === "clients" ? wanted.get("q") || "" : "";
    state.statementSort = { key: oneOf(wanted.get("sort"), statementColumns.map((column) => column.key), "total_ms"), down: wanted.get("order") !== "up" };
    state.clientState = oneOf(wanted.get("state"), clientStates.map(([key]) => key), "all");
    state.eventLevel = oneOf(wanted.get("level"), ["all", "error", "warning", "info"], "all");
  }

  // tags: console_ui
  function writeUrl() {
    const { key, down } = state.statementSort;
    const values = {
      overview: { range: state.window === "5m" ? "" : state.window },
      statements: { q: byId("statements-filter").value.trim(), sort: key === "total_ms" ? "" : key, order: down ? "" : "up" },
      clients: { q: byId("clients-filter").value.trim(), state: state.clientState === "all" ? "" : state.clientState },
      events: { level: state.eventLevel === "all" ? "" : state.eventLevel },
    }[state.route] || {};
    const query = new URLSearchParams(Object.entries(values).filter(([, value]) => value)).toString();
    history.replaceState(null, "", `#${state.route}${query ? `?${query}` : ""}`);
  }

  // tags: console_ui
  function navigate(moveFocus) {
    if (location.hash === "#content") return;
    readUrl();
    for (const view of document.querySelectorAll("[data-view]")) view.hidden = view.dataset.view !== state.route;
    for (const link of document.querySelectorAll("[data-nav]")) {
      if (link.dataset.nav === state.route) link.setAttribute("aria-current", "page");
      else link.removeAttribute("aria-current");
    }
    if (!state.signedIn) return;
    render();
    refresh();
    if (moveFocus) {
      window.scrollTo(0, 0);
      byId("content").focus({ preventScroll: true });
    }
  }

  const themeKey = "database-accelerator-theme";

  // tags: console_ui
  function savedTheme() {
    try { return localStorage.getItem(themeKey); } catch { return null; }
  }

  // tags: console_ui
  function switchTheme() {
    const dark = document.documentElement.dataset.theme ? document.documentElement.dataset.theme === "dark" : matchMedia("(prefers-color-scheme: dark)").matches;
    const next = dark ? "light" : "dark";
    document.documentElement.dataset.theme = next;
    try { localStorage.setItem(themeKey, next); } catch { /* private window */ }
  }

  // tags: console_ui
  function wire() {
    byId("login-form").addEventListener("submit", signIn);
    byId("sign-out").addEventListener("click", signOut);
    byId("theme").addEventListener("click", switchTheme);
    byId("open-palette").addEventListener("click", openPalette);
    byId("window").addEventListener("change", (event) => { state.window = event.target.value; writeUrl(); hover(null); refresh(); });
    byId("numbers").addEventListener("toggle", renderTraffic);
    byId("statements-filter").addEventListener("input", () => { writeUrl(); renderStatements(); });
    byId("clients-filter").addEventListener("input", () => { state.clientRows = rowsShown; writeUrl(); renderClients(); });
    byId("clients-more").addEventListener("click", () => { state.clientRows += rowsShown; renderClients(); });
    byId("disconnect-confirm").addEventListener("click", disconnect);
    byId("statement-copy").addEventListener("click", () => copy(byId("statement-sql").textContent, "SQL"));
    byId("connect-copy").addEventListener("click", () => copy(byId("connect-code").textContent, "Settings"));
    byId("metrics-copy").addEventListener("click", () => copy(byId("metrics-code").textContent, "Configuration"));
    byId("connect-tabs").addEventListener("keydown", (event) => {
      const step = { ArrowRight: 1, ArrowLeft: -1 }[event.key];
      if (!step) return;
      const keys = Object.keys(snippets);
      state.connectTab = keys[(keys.indexOf(state.connectTab) + step + keys.length) % keys.length];
      renderConnect();
      byId(`tab-${state.connectTab}`).focus();
    });
    byId("palette-input").addEventListener("input", () => { palette.at = 0; renderPalette(); });
    byId("palette-input").addEventListener("keydown", (event) => {
      const step = { ArrowDown: 1, ArrowUp: -1 }[event.key];
      if (step && palette.choices.length) {
        event.preventDefault();
        palette.at = (palette.at + step + palette.choices.length) % palette.choices.length;
        markPalette();
      } else if (event.key === "Enter") {
        event.preventDefault();
        runPalette(palette.at);
      }
    });
    for (const dialog of document.querySelectorAll("dialog")) {
      dialog.addEventListener("click", (event) => { if (event.target === dialog || event.target.hasAttribute("data-close")) dialog.close(); });
    }
    document.addEventListener("keydown", (event) => {
      if ((event.ctrlKey || event.metaKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        openPalette();
      }
    });
    document.addEventListener("visibilitychange", () => { if (!document.hidden && state.signedIn) refresh(); });
    window.addEventListener("hashchange", () => navigate(true));
  }

  if (savedTheme()) document.documentElement.dataset.theme = savedTheme();
  if (/Mac|iPhone|iPad/.test(navigator.platform)) byId("palette-key").textContent = "⌘ K";
  buildCharts();
  buildStatementHead();
  wire();
  navigate(false);
  start();
})();
