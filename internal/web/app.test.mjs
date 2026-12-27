import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {test} from 'node:test';
import {setImmediate as settle} from 'node:timers/promises';
import {runInNewContext} from 'node:vm';

const script = readFileSync(new URL('./static/app.js', import.meta.url), 'utf8');
const status = {now: new Date().toISOString(), active: [], files: [], events: [], free: 1, used: 0, minFree: 0};
const event = {preventDefault: noop};

// noop replaces browser effects unrelated to the tested action.
function noop() {}

// page runs the embedded client with isolated controls and a manually driven poll.
async function page() {
  const elements = new Map();
  const listeners = {};
  const requests = [];
  const replies = [new Response(null, {status: 401})];
  let poll;
  // Cache controls by ID so the test and client share the same state.
  function get(id) {
    if (!elements.has(id)) elements.set(id, {
      hidden: true, open: false, classList: {toggle: noop}, fields: {},
      elements: {minutes: {valueAsNumber: 5}}, focus: noop, attributes: {},
      // Expose the current combobox state to accessibility assertions.
      setAttribute(name, value) { this.attributes[name] = value; },
      // Clear stale option references when the list closes.
      removeAttribute(name) { delete this.attributes[name]; },
      // Simulate valid input for timer preview.
      checkValidity() { return true; },
      // Represent the first button and inline error separately on each form.
      querySelector(selector) { return get(id + selector); },
      // Track modal changes independently of the visible panel.
      showModal() { this.open = true; },
      // Simulate native dismissal.
      close() { this.open = false; },
      // Preserve list state for logout assertions.
      replaceChildren(...items) { this.children = this.items = items; },
      // A stale reset would discard the next form's values.
      reset() { this.fields = {}; }
    });
    return elements.get(id);
  }
  const context = {
    document: {getElementById: get,
      // Let tests dispatch focus and pointer events without a browser.
      addEventListener(type, fn) { listeners[type] = fn; },
      // Model selection and keyboard activation of a listbox option.
      createElement() {
        return {setAttribute: noop, scrollIntoView: noop,
          // Enter activates the same handler as a pointer click.
          click() { this.onclick(); }
        };
      }
    }, window: {}, location: {hash: ''},
    history: {replaceState: noop, pushState: noop}, AbortSignal, DOMException,
    clearTimeout: noop, setTimeout: noop,
    // Use form values without requiring a browser DOM implementation.
    FormData: function FormData(form) { return Object.entries(form.fields); },
    // Capture the scheduled callback without sleeping five seconds.
    setInterval(fn) { poll = fn; },
    // Queue responses explicitly, including delayed requests.
    fetch(path, options) {
      requests.push(options.method + ' ' + path);
      return replies.shift();
    }
  };
  runInNewContext(script, context);
  await settle();
  return {get, replies, requests, poll, context, listeners};
}

// Explain an unconfirmed login only until a status request establishes the session.
test('explain rejected session cookies and allow another login', async () => {
  for (const protocol of ['http:', 'https:']) {
    const {get, replies, requests, poll, context} = await page();
    context.location.protocol = protocol;
    const error = get('loginForm.error');
    assert.equal(error.textContent, '');
    replies.push(new Response(null, {status: 204}), Response.json({}, {status: 401}));
    await get('loginForm').onsubmit(event);
    assert.equal(get('auth').hidden, false);
    assert.match(error.textContent, /Не удалось сохранить сессию/);
    assert.match(error.textContent, protocol === 'http:' ? /Используйте HTTPS/ : /разрешены ли cookie/);
    poll();
    assert.equal(requests.length, 3);

    replies.push(new Response(null, {status: 204}), Response.json(status), Response.json({}, {status: 401}));
    await get('loginForm').onsubmit(event);
    assert.equal(get('home').hidden, false);
    assert.equal(error.textContent, '');
    poll();
    await settle();
    assert.equal(get('auth').hidden, false);
    assert.equal(error.textContent, '');
  }
});

// A transient failure must leave cookie confirmation pending across polls.
test('report a missing session after a temporary status error', async () => {
  const {get, replies, poll} = await page();
  replies.push(new Response(null, {status: 204}), Response.json({}, {status: 503}), Response.json({}, {status: 401}));
  await get('loginForm').onsubmit(event);
  poll();
  await settle();
  assert.match(get('loginForm.error').textContent, /Не удалось сохранить сессию/);
});

// A temporary dashboard failure must not require another login.
test('resume status polling after login and a 503', async () => {
  const {get, replies, requests, poll} = await page();
  replies.push(new Response(null, {status: 204}), Response.json({}, {status: 503}), Response.json(status));
  await get('loginForm').onsubmit(event);
  assert.equal(get('loading').hidden, false);
  poll();
  await settle();
  assert.equal(get('home').hidden, false);
  assert.deepEqual(requests.slice(1), ['POST /api/login', 'GET /api/status', 'GET /api/status']);
});

// Status failures must leave session revocation available even if polling recovers during logout.
test('sign out from a site-labelled connection warning', async () => {
  const {get, replies, poll, requests} = await page();
  const siteName = 'Дом';
  replies.push(new Response(null, {status: 204}), Response.json({...status, siteName}));
  await get('loginForm').onsubmit(event);
  for (const response of [new Response('Bad Gateway', {status: 502}), new Response('Bad Gateway', {status: 502}),
    Response.json({error: 'Ошибка сервера Дом'}, {status: 500})]) {
    replies.push(response);
    poll();
    await settle();
  }
  assert.equal(get('connection').hidden, false);
  assert.equal(get('connectionMessage').textContent, 'Ошибка сервера Дом');
  const delayed = Promise.withResolvers();
  replies.push(delayed.promise, Response.json({...status, siteName}));
  const logout = get('connectionLogout').onclick(event);
  assert.equal(requests.at(-1), 'POST /api/logout');
  poll();
  await settle();
  assert.equal(get('connection').hidden, true);
  assert.equal(get('logout').disabled, true);
  delayed.resolve(new Response(null, {status: 204}));
  await logout;
  assert.equal(get('auth').hidden, false);
  assert.equal(get('connectionMessage').textContent, '');
  assert.equal(get('siteName').textContent, '');
});

// The proxy fallback uses only the most recent authenticated status.
test('label proxy errors only for named sites', async () => {
  for (const siteName of ['', 'Дом']) {
    const {get, replies, poll} = await page();
    replies.push(new Response(null, {status: 204}), Response.json({...status, siteName}));
    await get('loginForm').onsubmit(event);
    for (let i = 0; i < 2; i++) {
      replies.push(new Response('Bad Gateway', {status: 502}));
      poll();
      await settle();
      assert.equal(get('connection').hidden, i === 0);
    }
    assert.equal(get('connectionMessage').textContent, siteName ? 'Ошибка сервера Дом' : 'Ошибка сервера');
  }
});

// A rejected login stays on the form, but a rejected logout clears private data.
test('differentiate login and logout failures', async () => {
  const {get, replies, poll, requests} = await page();
  replies.push(Response.json({error: 'bad login'}, {status: 401}));
  await get('loginForm').onsubmit(event);
  assert.equal(get('loginForm.error').textContent, 'bad login');
  replies.push(new Response(null, {status: 204}), Response.json(status), Response.json({}, {status: 401}));
  await get('loginForm').onsubmit(event);
  get('fileList').replaceChildren('private');
  await get('logout').onclick(event);
  assert.equal(get('auth').hidden, false);
  assert.equal(get('loginForm.error').textContent, '');
  assert.equal(get('home').hidden, true);
  assert.equal(get('fileList').items.length, 0);
  poll();
  assert.equal(requests.at(-1), 'POST /api/logout');
});

// Neither success nor failure may overwrite the next recording form.
test('ignore late recording responses', async () => {
  for (const code of [200, 409]) {
    const {get, replies, requests} = await page();
    replies.push(Response.json([]));
    await get('add').onclick();
    const form = get('newForm');
    form.fields = {url: 'https://example.invalid/', name: 'first'};
    const pending = Promise.withResolvers();
    replies.push(pending.promise);
    const submit = form.onsubmit(event);
    get('dismiss').onclick();
    replies.push(Response.json([]));
    await get('add').onclick();
    form.fields.name = 'second';
    pending.resolve(Response.json({id: 'ABC', error: 'conflict'}, {status: code}));
    await submit;
    assert.deepEqual(requests.slice(1), ['GET /api/recent', 'POST /api/recordings', 'GET /api/recent']);
    assert.equal(form.fields.name, 'second');
    assert.equal(get('sheet').open, true);
    assert.equal(get('sheet.error').textContent, '');
  }
});

// Both timer actions must lock together, including while another panel is opened.
test('serialize timer requests and keep the new panel open', async () => {
  for (const clearFirst of [true, false]) {
    const {get, replies, requests, context} = await page();
    runInNewContext("current = {id: 'ABC', deadline: null}", context);
    get('timer').onclick();
    const pending = Promise.withResolvers();
    replies.push(pending.promise);
    const apply = get('timerForm').onsubmit;
    const clear = get('clearTimer').onclick;
    const first = (clearFirst ? clear : apply)(event);
    assert.ok(get('timerFormbutton').disabled && get('clearTimer').disabled);
    await (clearFirst ? apply : clear)(event);
    get('dismiss').onclick();
    replies.push(Response.json([]));
    await get('add').onclick();
    pending.resolve(new Response(null, {status: 204}));
    await first;
    assert.deepEqual(requests.slice(1), ['PUT /api/recordings/ABC/timer', 'GET /api/recent']);
    assert.equal(get('sheet').open, true);
    assert.ok(!get('timerFormbutton').disabled && !get('clearTimer').disabled);
  }
});

// A retry keeps the original timer and stop controls available while parts change.
test('show the reconnect countdown until recording resumes', async () => {
  const {get, context} = await page();
  const start = Date.now() - 3600000;
  context.part = {
    id: 'ABC', name: 'show-retry-001', state: 'reconnecting', size: 0,
    started: new Date(start).toISOString(),
    reconnectDeadline: new Date(Date.now() + 150000).toISOString()
  };
  runInNewContext('renderDetail(part)', context);
  assert.match(get('state').textContent, /Переподключение… · 2 мин \d+ с/);
  assert.equal(get('recName').textContent, 'show-retry-001');
  assert.equal(get('size').textContent, '0 МБ');
  assert.equal(get('stop').disabled, false);
  assert.equal(get('timer').disabled, false);
  context.part = {...context.part, state: 'recording', size: 2097152, reconnectDeadline: undefined};
  runInNewContext('renderDetail(part)', context);
  assert.equal(get('state').textContent, 'Идёт запись');
  assert.equal(get('size').textContent, '2 МБ');
  assert.match(get('elapsed').textContent, /1 ч/);
});

// Search ignores case, but choosing an option preserves the entire signed URL.
test('filter, choose and edit recent URLs', async () => {
  const {get, replies} = await page();
  const urls = ['https://example.invalid/A?Key=AbC', 'https://example.invalid/b'];
  replies.push(Response.json(urls));
  await get('add').onclick();
  const input = get('streamURL'), toggle = get('recentToggle'), list = get('recentList');
  assert.equal(toggle.hidden, false);
  assert.equal(list.hidden, true);
  toggle.onclick();
  assert.equal(list.children.length, 2);
  list.children[1].click();
  assert.equal(input.value, urls[1]);
  input.value = 'key=abc';
  input.oninput();
  assert.equal(list.children.length, 1);
  input.onkeydown({...event, key: 'ArrowDown'});
  input.onkeydown({...event, key: 'Enter'});
  assert.equal(input.value, urls[0]);
  assert.equal(list.hidden, true);
  input.value += 'edited';
  input.oninput();
  assert.equal(list.hidden, true);
  toggle.onclick();
  input.onkeydown({...event, key: 'Escape'});
  assert.equal(list.hidden, true);
  assert.equal(input.value, urls[0] + 'edited');
  assert.equal(get('sheet').open, true);
});

// Mobile keyboards and native validation can focus the filename without a Tab or pointer event.
test('dismiss suggestions only when focus moves outside the combobox', async () => {
  const {get, replies, listeners} = await page();
  const input = get('streamURL'), toggle = get('recentToggle'), list = get('recentList');
  // Model the two focusable controls and dynamic listbox options.
  get('urlCombo').contains = target => target === input || target === toggle || list.children.includes(target);
  replies.push(Response.json(['https://example.invalid/a', 'https://example.invalid/b']));
  await get('add').onclick();
  toggle.onclick();
  listeners.focusin({target: toggle});
  listeners.pointerdown({target: list.children[1]});
  list.children[1].click();
  assert.equal(input.value, 'https://example.invalid/b');
  toggle.onclick();
  input.onkeydown({...event, key: 'ArrowDown'});
  assert.equal(input.attributes['aria-activedescendant'], 'recent-0');
  listeners.focusin({target: get('filename')});
  assert.equal(list.hidden, true);
  assert.equal(input.attributes['aria-expanded'], 'false');
  assert.equal(toggle.attributes['aria-expanded'], 'false');
  assert.equal(input.attributes['aria-activedescendant'], undefined);
  assert.equal(input.value, 'https://example.invalid/b');
});

// Optional history must not block typing or populate a later dialog.
test('ignore stale and unavailable history', async () => {
  const {get, replies} = await page();
  const delayed = Promise.withResolvers();
  replies.push(delayed.promise, Response.json({}, {status: 503}));
  const first = get('add').onclick();
  get('dismiss').onclick();
  await get('add').onclick();
  get('streamURL').value = 'https://example.invalid/';
  delayed.resolve(Response.json(['https://old.invalid/']));
  await first;
  assert.equal(get('recentToggle').hidden, true);
  assert.equal(get('streamURL').value, 'https://example.invalid/');
});
