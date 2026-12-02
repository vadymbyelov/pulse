/**
 * Browser-state regression tests using only Node's built-in test runner.
 *
 * Run with `node --test web/app.test.cjs`. For a Java reader, node:test plays
 * JUnit's role; vm provides an isolated JavaScript context for each test. We
 * execute the real browser script and control its network promises and clock.
 * The tiny DOM double covers rendering/state transitions, not browser layout.
 */
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");
const vm = require("node:vm");
const source = fs.readFileSync(path.join(__dirname, "app.js"), "utf8");

/**
 * Create a controllable Promise, like a Java CompletableFuture completed by a test.
 * @returns {{promise: Promise, resolve: Function, reject: Function}} Deferred result.
 */
function deferred() {
  let resolve, reject;
  const promise = new Promise((yes, no) => {
    resolve = yes;
    reject = no;
  });
  return { promise, resolve, reject };
}

/**
 * Let already-scheduled Promise continuations run without an arbitrary sleep.
 * @returns {Promise<void>} Resolves at the next event-loop turn.
 */
function settle() {
  return new Promise(setImmediate);
}

/**
 * Build one account snapshot, matching the JSON shape returned by the API.
 * @param {string} id Account identifier; also makes test output easy to recognize.
 * @param {Array} monitors Monitor fixtures for this account.
 * @returns {Object} A fresh dashboard/public snapshot.
 */
function snapshot(id = "a", monitors = []) {
  return {
    account: {
      id,
      name: `Account ${id}`,
      email: `${id}@example.com`,
      slug: id,
      published: true,
    },
    monitors,
    incidents: [],
    now: "2026-10-13T12:00:00.000Z",
  };
}

/**
 * Build an operational monitor with a known last-observation time.
 * @param {string} id Unique monitor identifier and display-name suffix.
 * @returns {Object} Monitor DTO with the fields used by the browser templates.
 */
function monitor(id) {
  return {
    id,
    name: `API ${id}`,
    url: `https://${id}.example.com/health`,
    interval: 30,
    timeout: 5,
    last_checked: "2026-10-13T12:00:00.000Z",
    state: "up",
    paused: false,
    public: true,
    uptime: 100,
    latency: 5,
    average_latency: 5,
    check_count: 1,
  };
}

/**
 * Build distinguishable history so the wrong monitor's response cannot pass.
 * @param {Object} item Monitor fixture owning these checks.
 * @returns {Object} Monitor-detail response containing an identifying diagnostic.
 */
function detail(item) {
  return {
    monitor: item,
    chart: [],
    checks: [
      {
        at: item.last_checked,
        success: false,
        error: `Diagnostic for ${item.id}`,
      },
    ],
  };
}

/**
 * Construct an API-style HTTP error without making a real network request.
 * @param {number} status HTTP status used by the application's error branches.
 * @returns {Error} Error with the same status property as api() supplies.
 */
function httpError(status) {
  return Object.assign(new Error(`HTTP ${status}`), { status });
}

/**
 * Load the real application into an isolated browser-like test context.
 *
 * Timer callbacks are collected instead of scheduled, so tests advance a clock
 * deterministically. DOM setters retain markup for assertions. This deliberately
 * does not pretend to verify CSS layout or native dialog behavior.
 *
 * @param {string} pathname URL selecting the private or public application.
 * @returns {Promise<Object>} Script evaluator, element lookup, and event helpers.
 */
async function browser(pathname = "/") {
  const elements = new Map();
  const intervals = [];
  const timeouts = new Map();
  let nextTimeout = 0;
  let dialogOpen = false;
  /**
   * Return a stable minimal DOM element, creating it the first time it is requested.
   * @param {string} id Element identifier used by the browser application.
   * @returns {Object} Element double with markup, classes, and delegated listeners.
   */
  function element(id) {
    if (!elements.has(id)) {
      const classes = new Set();
      elements.set(id, {
        innerHTML: "",
        textContent: "",
        hidden: false,
        listeners: {},
        classList: {
          /** @param {string} name Class to add. @returns {void} */
          add(name) {
            classes.add(name);
          },
          /** @param {string} name Class name. @param {boolean} on Desired presence. @returns {void} */
          toggle(name, on) {
            if (on) classes.add(name);
            else classes.delete(name);
          },
        },
        /** @param {string} name Event name. @param {Function} callback Handler. @returns {void} */
        addEventListener(name, callback) {
          this.listeners[name] = callback;
        },
      });
    }
    return elements.get(id);
  }
  class FakeEventSource {
    static OPEN = 1;
    static CLOSED = 2;
    /** @param {string} url Event-stream URL. Creates a connecting stream. */
    constructor(url) {
      this.url = url;
      this.readyState = 0;
      this.listeners = {};
    }
    /** @returns {void} Records an explicit close, as a real EventSource would. */
    close() {
      this.readyState = 2;
    }
    /** @param {string} name Event name. @param {Function} callback Listener. @returns {void} */
    addEventListener(name, callback) {
      this.listeners[name] = callback;
    }
  }
  class FakeFormData {
    /** @param {Object} form Test form containing a Map-like values object. */
    constructor(form) {
      this.values = form.values;
    }
    /** @param {string} name Field name. @returns {*} Field value. */
    get(name) {
      return this.values[name];
    }
    /** @param {string} name Field name. @returns {boolean} Whether the field exists. */
    has(name) {
      return Object.hasOwn(this.values, name);
    }
  }
  const context = vm.createContext({
    document: {
      getElementById: element,
      querySelector: () => (dialogOpen ? {} : null),
    },
    location: { pathname, origin: "http://localhost:8080" },
    EventSource: FakeEventSource,
    FormData: FakeFormData,
    fetch: async () => ({
      ok: false,
      status: 401,
      json: async () => ({ error: "Sign in" }),
    }),
    setInterval: (callback) => {
      intervals.push(callback);
      return intervals.length;
    },
    /** @param {Function} callback Timer body. @param {number} delay Requested delay. @returns {number} Timer ID. */
    setTimeout(callback, delay) {
      const id = ++nextTimeout;
      timeouts.set(id, { callback, delay, cancelled: false });
      return id;
    },
    /** @param {number} id Timer to cancel. @returns {void} Records cancellation without deleting its callback. */
    clearTimeout(id) {
      if (timeouts.has(id)) timeouts.get(id).cancelled = true;
    },
    console,
  });
  /** @param {string} script JavaScript executed in this test's app context. @returns {*} Script result. */
  function run(script) {
    return vm.runInContext(script, context);
  }
  run(source);
  await settle();
  run('Date.now = () => new Date("2026-10-13T12:00:00.000Z").getTime()');
  return {
    context,
    element,
    run,
    timeouts,
    /** @param {Object} dataset Button data attributes. @returns {Promise<void>} Actual click-handler completion. */
    click(dataset) {
      return element("app").listeners.click({
        target: { closest: () => ({ dataset, disabled: false }) },
      });
    },
    /** @returns {Promise<void>} Completes the real authentication-submit handler. */
    signIn() {
      const button = {};
      const error = {};
      const form = {
        id: "auth-form",
        values: { email: "b@example.com", password: "test password" },
        querySelector: (selector) => (selector === ".error" ? error : button),
      };
      return element("app").listeners.submit({
        target: form,
        preventDefault() {},
      });
    },
    /** @returns {void} Runs clock callbacks at the current injected time. */
    tick() {
      for (const callback of intervals) callback();
    },
    /** @param {boolean} open Whether a dialog is currently open. @returns {void} */
    setDialogOpen(open) {
      dialogOpen = open;
    },
  };
}

test("a dashboard response completed after logout cannot restore the workspace", async () => {
  const b = await browser();
  const pending = deferred();
  b.context.fixture = snapshot();
  b.context.request = (url) =>
    url === "/api/dashboard" ? pending.promise : Promise.resolve({});
  b.run("state.data = fixture; shell(); connect(); api = request");
  const refresh = b.run("refresh()");
  await b.click({ action: "logout" });
  pending.resolve(snapshot());
  await refresh;
  assert.match(b.element("app").innerHTML, /Welcome back/);
  assert.equal(b.run("state.data"), null);
});

test("switching monitors starts current work immediately and ignores old history", async () => {
  const b = await browser();
  const a = monitor("a"),
    second = monitor("b"),
    pending = deferred();
  b.context.fixture = snapshot("owner", [a, second]);
  b.context.request = async (url) =>
    url === "/api/dashboard"
      ? b.context.fixture
      : url === "/api/monitors/a"
        ? pending.promise
        : detail(second);
  b.run('state.data = fixture; selectMonitor("a"); api = request');
  const oldRefresh = b.run("refresh()");
  await settle();
  await b.click({ view: "monitors" });
  await b.click({ monitor: "b" });
  assert.match(b.element("content").innerHTML, /API b/);
  assert.match(b.element("content").innerHTML, /Diagnostic for b/);
  pending.resolve(detail(a));
  await oldRefresh;
  assert.doesNotMatch(b.element("content").innerHTML, /Diagnostic for a/);
  assert.equal(b.run("state.detail.monitor.id"), "b");
});

test("authentication expiry clears selection and a different account can sign in", async () => {
  const b = await browser();
  b.context.fixture = snapshot("a", [monitor("a")]);
  b.context.rejectRequest = async () => {
    throw httpError(401);
  };
  b.run('state.data = fixture; selectMonitor("a"); api = rejectRequest');
  await b.run("refresh()");
  assert.equal(b.run("state.selected"), null);
  assert.equal(b.run("state.detail"), null);
  const requests = [];
  b.context.request = async (url) => {
    requests.push(url);
    if (url === "/api/login") return {};
    if (url === "/api/dashboard") return snapshot("b");
    throw httpError(404);
  };
  b.run("api = request");
  await b.signIn();
  assert.match(b.element("app").innerHTML, /Account b/);
  assert.deepEqual(requests, ["/api/login", "/api/dashboard"]);
});

test("an obsolete 401 cannot sign out a freshly authenticated account", async () => {
  const b = await browser();
  const pending = deferred();
  b.context.request = () => pending.promise;
  b.run("api = request");
  const oldRefresh = b.run("refresh()");
  b.context.request = async (url) =>
    url === "/api/login" ? {} : snapshot("b");
  b.run("api = request");
  await b.signIn();
  pending.reject(httpError(401));
  await oldRefresh;
  assert.match(b.element("app").innerHTML, /Account b/);
  assert.equal(b.run("state.data.account.id"), "b");
});

test("monitor deletion between snapshot and detail returns to a usable overview", async () => {
  const b = await browser();
  const deleted = monitor("deleted");
  b.context.fixture = snapshot("a", [deleted]);
  b.context.request = async (url) => {
    if (url === "/api/dashboard") return b.context.fixture;
    throw httpError(404);
  };
  b.run('state.data = fixture; selectMonitor("deleted"); api = request');
  await b.run("refresh()");
  assert.equal(b.run("state.selected"), null);
  assert.equal(b.run("state.detail"), null);
  assert.match(b.element("content").innerHTML, /Service overview/);
  assert.doesNotMatch(b.element("content").innerHTML, /API deleted/);
});

test("a selected monitor missing from the next snapshot needs no detail request", async () => {
  const b = await browser();
  const requests = [];
  b.context.request = async (url) => {
    requests.push(url);
    return snapshot("a");
  };
  b.run('selectMonitor("deleted"); api = request');
  await b.run("refresh()");
  assert.deepEqual(requests, ["/api/dashboard"]);
  assert.equal(b.run("state.selected"), null);
  assert.match(b.element("content").innerHTML, /Service overview/);
});

test("an update received during refresh is queued rather than dropped", async () => {
  const b = await browser();
  const pending = deferred();
  let calls = 0;
  b.context.request = () =>
    ++calls === 1 ? pending.promise : Promise.resolve(snapshot("latest"));
  b.run("api = request");
  const first = b.run("refresh()");
  const second = b.run("refresh()");
  pending.resolve(snapshot("earlier"));
  await Promise.all([first, second]);
  assert.equal(calls, 2);
  assert.equal(b.run("state.data.account.id"), "latest");
});

test("a changed account discards the previous selection and its old stream", async () => {
  const b = await browser();
  b.context.fixture = snapshot("a", [monitor("a")]);
  const requests = [];
  b.context.request = async (url) => {
    requests.push(url);
    return snapshot("b", [monitor("b")]);
  };
  b.run(
    'state.data = fixture; selectMonitor("a"); connect(); globalThis.oldStream = state.stream; api = request',
  );
  await b.run("refresh()");
  assert.equal(b.run("state.selected"), null);
  assert.equal(b.run("state.detail"), null);
  assert.equal(b.run("oldStream.readyState"), 2);
  assert.notEqual(b.run("oldStream"), b.run("state.stream"));
  b.run(
    "oldStream.listeners.update(); oldStream.listeners.revoked(); oldStream.onerror()",
  );
  await settle();
  assert.deepEqual(requests, ["/api/dashboard"]);
  assert.match(b.element("app").innerHTML, /Account b/);
  assert.doesNotMatch(b.element("content").innerHTML, /API a/);
});

test("disconnected public status becomes stale while preserving reconnect feedback", async () => {
  const b = await browser("/status/a");
  b.context.request = async () => snapshot("a", [monitor("a")]);
  b.run("api = request");
  await b.run("refresh()");
  b.run("connect(); state.stream.onerror()");
  assert.match(b.element("app").innerHTML, /All systems operational/);
  b.run('Date.now = () => new Date("2026-10-13T12:02:00.000Z").getTime()');
  b.tick();
  assert.doesNotMatch(b.element("app").innerHTML, /All systems operational/);
  assert.match(b.element("app").innerHTML, /Waiting for current service data/);
  assert.match(b.element("app").innerHTML, /No recent data/);
  assert.match(b.element("app").innerHTML, /Reconnecting/);
});

test("freshness clock preserves open forms and redraws after they close", async () => {
  const b = await browser();
  b.context.request = async () => snapshot("a", [monitor("a")]);
  b.run("api = request");
  await b.run("refresh()");
  b.setDialogOpen(true);
  const previous = b.element("content").innerHTML;
  b.run('Date.now = () => new Date("2026-10-13T12:02:00.000Z").getTime()');
  b.tick();
  assert.equal(b.element("content").innerHTML, previous);
  b.setDialogOpen(false);
  b.tick();
  assert.match(b.element("content").innerHTML, /No recent data/);
});

test("an unpublished status page is not resurrected by the freshness clock", async () => {
  const b = await browser("/status/a");
  b.context.request = async () => snapshot("a", [monitor("a")]);
  b.run("api = request");
  await b.run("refresh()");
  b.context.request = async () => {
    throw httpError(404);
  };
  b.run("api = request");
  await b.run("refresh()");
  b.tick();
  assert.match(b.element("app").innerHTML, /Status page unavailable/);
  assert.equal(b.run("state.data"), null);
});

test("CLOSED streams retry with capped backoff; CONNECTING uses native reconnection", async () => {
  const b = await browser();
  b.context.fixture = snapshot("a", [monitor("a")]);
  b.context.request = async () => b.context.fixture;
  b.run(
    "state.data = fixture; api = request; connect(); state.stream.onerror()",
  );
  assert.equal(b.run("state.reconnectTimer"), null);

  const delays = [];
  for (let attempt = 0; attempt < 7; attempt++) {
    const previous = b.run("state.stream");
    b.run(
      "state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
    );
    const id = b.run("state.reconnectTimer");
    const timer = b.timeouts.get(id);
    delays.push(timer.delay);
    b.run("state.stream.onerror()");
    assert.equal(
      b.run("state.reconnectTimer"),
      id,
      "one pending reconnect per stream",
    );
    await timer.callback();
    assert.notEqual(b.run("state.stream"), previous);
  }
  assert.deepEqual(delays, [1000, 2000, 4000, 8000, 16000, 30000, 30000]);
  b.run("state.stream.readyState = EventSource.OPEN; state.stream.onopen()");
  assert.equal(b.run("state.reconnectDelay"), 1000);
  assert.equal(b.run("state.connectionMessage"), "");
  assert.equal(b.run("state.reconnectTimer"), null);
});

test("logout cancels CLOSED-stream retries and makes queued callbacks harmless", async () => {
  const b = await browser();
  b.context.fixture = snapshot("a");
  b.context.request = async () => ({});
  b.run(
    "state.data = fixture; api = request; connect(); state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
  );
  const timer = b.timeouts.get(b.run("state.reconnectTimer"));
  await b.click({ action: "logout" });
  assert.equal(timer.cancelled, true);
  // A callback may already be in the event queue when cancellation happens.
  // Calling it deliberately checks the ownership guard as well as clearTimeout.
  timer.callback();
  assert.equal(b.run("state.stream"), null);
  assert.equal(b.run("state.reconnectTimer"), null);
  assert.match(b.element("app").innerHTML, /Welcome back/);
});

test("explicit stream revocation cancels retries without reopening access", async () => {
  const b = await browser("/status/a");
  b.context.fixture = snapshot("a");
  b.context.request = async () => {
    throw httpError(404);
  };
  b.run(
    "state.data = fixture; api = request; connect(); globalThis.revokedStream = state.stream; state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
  );
  const timer = b.timeouts.get(b.run("state.reconnectTimer"));
  b.run("revokedStream.listeners.revoked(); revokedStream.onerror()");
  timer.callback();
  await settle();
  assert.equal(timer.cancelled, true);
  assert.equal(b.run("state.stream"), null);
  assert.equal(b.run("state.reconnectTimer"), null);
  assert.match(b.element("app").innerHTML, /Status page unavailable/);
});

test("changing visibility while pause is pending preserves both requested changes", async () => {
  const b = await browser();
  const item = monitor("a");
  const saved = { ...item };
  const paused = deferred();
  const patches = [];
  b.context.fixture = snapshot("owner", [item]);
  b.context.request = async (url, method, body) => {
    if (method === "PATCH") {
      patches.push({ ...body });
      // Simulate the server's partial update semantics. Each operation changes
      // only keys included by the caller, as PostgreSQL's update now does.
      Object.assign(saved, body);
      if (patches.length === 1) await paused.promise;
      return {};
    }
    if (url === "/api/dashboard") return snapshot("owner", [{ ...saved }]);
    return detail(saved);
  };
  b.run('state.data = fixture; selectMonitor("a"); api = request');
  const pauseAction = b.click({ action: "pause" });
  await b.click({ action: "visibility" });
  paused.resolve({});
  await pauseAction;
  assert.deepEqual(patches, [{ paused: true }, { public: false }]);
  assert.equal(saved.paused, true);
  assert.equal(saved.public, false);
});

test("CLOSED retry recognizes expired authentication before opening another stream", async () => {
  const b = await browser();
  b.context.fixture = snapshot("a");
  let requests = 0;
  b.context.request = async () => {
    requests++;
    throw httpError(401);
  };
  b.run(
    "state.data = fixture; api = request; connect(); state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
  );
  const timer = b.timeouts.get(b.run("state.reconnectTimer"));
  await timer.callback();
  assert.equal(requests, 1);
  assert.equal(b.run("state.stream"), null);
  assert.equal(b.run("state.data"), null);
  assert.match(b.element("app").innerHTML, /Welcome back/);
});

test("CLOSED retry recognizes an unpublished page instead of retaining its snapshot", async () => {
  const b = await browser("/status/a");
  b.context.fixture = snapshot("a", [monitor("a")]);
  b.context.request = async () => {
    throw httpError(404);
  };
  b.run(
    "state.data = fixture; publicPage(); api = request; connect(); state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
  );
  const timer = b.timeouts.get(b.run("state.reconnectTimer"));
  await timer.callback();
  assert.equal(b.run("state.stream"), null);
  assert.equal(b.run("state.data"), null);
  assert.match(b.element("app").innerHTML, /Status page unavailable/);
});

test("transient snapshot failures during CLOSED retry preserve automatic recovery", async () => {
  const b = await browser();
  b.context.fixture = snapshot("a", [monitor("a")]);
  b.context.request = async () => {
    throw httpError(503);
  };
  b.run(
    "state.data = fixture; api = request; connect(); globalThis.failedStream = state.stream; state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
  );
  await b.timeouts.get(b.run("state.reconnectTimer")).callback();
  assert.notEqual(b.run("state.stream"), b.run("failedStream"));
  assert.equal(b.run("state.data.account.id"), "a");
  b.run("state.stream.readyState = EventSource.CLOSED; state.stream.onerror()");
  assert.equal(b.timeouts.get(b.run("state.reconnectTimer")).delay, 2000);
});

test("logout during retry revalidation cannot restore a snapshot or subscription", async () => {
  const b = await browser();
  const pending = deferred();
  b.context.fixture = snapshot("a");
  b.context.request = async (url) =>
    url === "/api/dashboard" ? pending.promise : {};
  b.run(
    "state.data = fixture; api = request; connect(); state.stream.readyState = EventSource.CLOSED; state.stream.onerror()",
  );
  const retry = b.timeouts.get(b.run("state.reconnectTimer")).callback();
  await b.click({ action: "logout" });
  pending.resolve(snapshot("a"));
  await retry;
  assert.equal(b.run("state.stream"), null);
  assert.equal(b.run("state.data"), null);
  assert.match(b.element("app").innerHTML, /Welcome back/);
});

test("deleting one monitor does not close another monitor opened while it is pending", async () => {
  const b = await browser();
  const first = monitor("a");
  const second = monitor("b");
  const deletion = deferred();
  let deleted = false;
  b.context.fixture = snapshot("owner", [first, second]);
  b.context.confirm = () => true;
  b.context.request = async (url, method) => {
    if (method === "DELETE") {
      assert.equal(url, "/api/monitors/a");
      await deletion.promise;
      deleted = true;
      return {};
    }
    if (url === "/api/dashboard")
      return snapshot("owner", deleted ? [second] : [first, second]);
    return detail(url.endsWith("/b") ? second : first);
  };
  b.run('state.data = fixture; selectMonitor("a"); api = request');
  const action = b.click({ action: "delete" });
  await b.click({ view: "monitors" });
  await b.click({ monitor: "b" });
  deletion.resolve({});
  await action;
  assert.equal(b.run("state.selected"), "b");
  assert.equal(b.run("state.detail.monitor.id"), "b");
  assert.match(b.element("content").innerHTML, /API b/);
});

test("publication feedback reflects the submitted value even after a live refresh", async () => {
  for (const published of [false, true]) {
    const b = await browser();
    const response = deferred();
    let saved = published;
    b.context.fixture = snapshot("owner");
    b.context.fixture.account.published = published;
    b.context.request = async (url, method, body) => {
      if (method === "PATCH") {
        assert.equal(url, "/api/status");
        saved = body.published;
        await response.promise;
        return {};
      }
      const next = snapshot("owner");
      next.account.published = saved;
      return next;
    };
    b.run("state.data = fixture; api = request");
    const action = b.click({ action: "publish" });
    // Simulate a server-sent event triggering a snapshot before the PATCH response.
    await b.run("refresh()");
    assert.equal(b.run("state.data.account.published"), !published);
    response.resolve({});
    await action;
    assert.equal(
      b.element("toast").textContent,
      published ? "Status page unpublished." : "Status page published.",
    );
  }
});

test("incident demo controls survive a live redraw and allow restoring a paused sample", async () => {
  const b = await browser();
  const response = deferred();
  const sample = monitor("demo");
  b.context.fixture = {...snapshot("owner", [sample]), demo_controls: true, demo_url: sample.url};
  const commands = [];
  b.context.request = async (url, method) => {
    assert.equal(method, "POST");
    commands.push(url);
    await response.promise;
  };
  b.run('state.data = fixture; state.view = "incidents"; api = request; shell()');
  assert.match(b.element("content").innerHTML, /Incident history[\s\S]*Latest incidents[\s\S]*<details class="panel" id="demo-controls">/);
  b.element("demo-controls").open = true;
  const failing = b.click({demoCommand: "fail"});
  b.run("shell()"); // A check update can rebuild the panel before the command returns.
  assert.match(b.element("content").innerHTML, /<details class="panel" id="demo-controls" open>/);
  assert.match(b.element("content").innerHTML, /data-demo-command="recover" aria-disabled="true"/);
  await b.click({demoCommand: "recover"});
  assert.deepEqual(commands, ["/api/demo/fail"]);
  response.resolve();
  await failing;
  assert.match(b.element("toast").textContent, /HTTP 503/);

  sample.paused = true;
  b.run("shell()");
  assert.match(b.element("content").innerHTML, /data-demo-command="fail" disabled/);
  await b.click({demoCommand: "recover"});
  assert.deepEqual(commands, ["/api/demo/fail", "/api/demo/recover"]);
  assert.match(b.element("toast").textContent, /HTTP 200/);
  b.element("demo-controls").open = false;
  b.run("shell()");
  assert.match(b.element("content").innerHTML, /<details class="panel" id="demo-controls">/);
});

test("private Status page links to Grafana and serializes start and stop", async () => {
  const b = await browser();
  const response = deferred();
  const grafana = "http://127.0.0.1:3000/d/pulse-incidents/pulse-incidents";
  b.context.fixture = {...snapshot("owner", []), grafana_url: grafana};
  const commands = [];
  b.context.request = async (url, method, data) => {
    assert.equal(url, "/api/demo/observability");
    assert.equal(method, "POST");
    commands.push(data.action);
    await response.promise;
  };
  b.run('state.data = fixture; state.view = "status"; api = request; shell()');
  assert.ok(b.element("content").innerHTML.includes(`href="${grafana}"`));
  assert.match(b.element("content").innerHTML, /Open Grafana dashboard/);
  const starting = b.click({observabilityCommand: "start"});
  b.run("shell()");
  assert.match(b.element("content").innerHTML, /Starting…/);
  await b.click({observabilityCommand: "stop"});
  assert.deepEqual(commands, ["start"]);
  response.resolve();
  await starting;
  assert.match(b.element("toast").textContent, /started/);
  await b.click({observabilityCommand: "stop"});
  assert.deepEqual(commands, ["start", "stop"]);
  assert.match(b.element("toast").textContent, /stopped/);

  b.run('delete state.data.grafana_url; shell()');
  assert.doesNotMatch(b.element("content").innerHTML, /Open Grafana dashboard/);
});
