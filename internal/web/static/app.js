'use strict';

// $ looks up a control in the shared page shell.
const $ = id => document.getElementById(id);

// text renders dynamic values as plain text, including user-supplied filenames.
const text = (id, value) => { $(id).textContent = value; };
const sheet = $('sheet');
const reasons = {
  reconnect_failed: 'Не удалось восстановить трансляцию за 5 минут',
  ended: 'Трансляция завершена', manual: 'Запись остановлена', timer: 'Таймер истёк',
  disk: 'Запись остановлена из-за нехватки места или ошибки диска',
  error: 'Ошибка записи. Проверьте ссылку и доступность трансляции',
  codec: 'Не удалось создать MP4. Проверьте кодек и формат потока'
};
const states = {reconnecting: 'Переподключение…', starting: 'Подключение…', recording: 'Идёт запись', stopping: 'Остановка…'};

// size formats bytes as whole MB or tenths of a GB with a decimal comma.
const size = n => n < 2 ** 30 ? Math.round(n / 2 ** 20) + ' МБ' : (n / 2 ** 30).toFixed(1).replace('.', ',') + ' ГБ';

// pad keeps single-digit date and time components two characters wide.
const pad = n => String(n).padStart(2, '0');

// date formats a server timestamp in the browser’s local time zone.
function date(value) {
  const d = new Date(value);
  return pad(d.getDate()) + '.' + pad(d.getMonth() + 1) + '.' + d.getFullYear() + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
}

// duration shows whole hours and minutes, including a label for sub-minute intervals.
function duration(ms) {
  const n = Math.floor(ms / 60000);
  if (n < 1) return 'менее 1 мин';
  if (n < 60) return n + ' мин';
  return Math.floor(n / 60) + ' ч' + (n % 60 ? ' ' + n % 60 + ' мин' : '');
}

let current, offset = 0, events, lastFiles, sequence = 0, timeout;

// now estimates server time using the offset from the latest status response.
const now = () => Date.now() + offset;

// recPath addresses a recording by its server-generated ID.
const recPath = id => '/api/recordings/' + id;

// filePath keeps the complete recording name in a single URL path segment.
const filePath = name => '/api/files/' + encodeURIComponent(name);

// remainingTime rounds partial minutes up until less than a minute remains.
function remainingTime(deadline) {
  const ms = Date.parse(deadline) - now();
  return duration(ms < 60000 ? ms : Math.ceil(ms / 60000) * 60000);
}

// stopTime includes the local date only when the timer crosses midnight.
function stopTime(value) {
  const local = date(value);
  return local.slice(0, 10) === date(now()).slice(0, 10) ? local.slice(11) : local;
}

// detailID extracts a recording ID from a recognized detail route.
const detailID = () => location.hash.match(/^#recording\/([A-Z2-7]+)$/)?.[1];

// toast replaces the current notification and resets its display time.
function toast(message) {
  clearTimeout(timeout);
  text('toast', message);
  $('toast').hidden = false;
  // Hide the current notification after the reading interval.
  timeout = setTimeout(() => { $('toast').hidden = true; }, 5500);
}

// screen shows one view, including the initial dashboard loading state.
function screen(id) {
  for (const page of ['home', 'auth', 'detail', 'loading']) $(page).hidden = page !== id;
}

// Only a fresh login needs cookie confirmation. Both initial checks and retries may poll.
let authState = 'unknown';
let session = 0, failures = 0, panelVersion = 0;

// connected clears only the network warning, preserving action notifications.
function connected() {
  failures = 0;
  $('connection').hidden = true;
}

// signedOut discards private data and optionally explains why sign-in failed.
function signedOut(message = '') {
  authState = 'signedOut';
  panelVersion++;
  session++;
  sequence++;
  connected();
  $('download').removeAttribute('href');
  sheet.close();
  events = lastFiles = current = undefined;
  $('fileList').replaceChildren();
  $('activeList').replaceChildren();
  $('newForm').reset();
  clearRecent();
  $('timerForm').reset();
  $('confirm').onclick = $('delete').onclick = null;
  $('toast').hidden = true;
  for (const id of ['source', 'log', 'recName', 'toast', 'sheetTitle', 'question', 'siteName', 'connectionMessage', 'used', 'free', 'limit',
                    'elapsed', 'size', 'remaining', 'currentTimer', 'preview', 'count']) text(id, '');
  history.replaceState(null, '', '/');
  screen('auth');
  login.querySelector('.error').textContent = message;
}

// request bounds both headers and body. Callers handle 401 only for current responses.
async function request(path, method = 'GET', body) {
  const generation = session;
  let res, data;
  try {
    res = await fetch(path, {method, signal: AbortSignal.timeout(15000),
      headers: body ? {'Content-Type': 'application/json'} : {}, body: JSON.stringify(body)});
    if (method !== 'HEAD' && res.status !== 204) data = await res.json();
  } catch (e) {
    if (e.name === 'AbortError' || generation !== session) throw new DOMException('', 'AbortError');
    if (e.name === 'TimeoutError') throw new Error('Сервер не ответил вовремя');
    if (e.name !== 'SyntaxError') throw new Error('Нет связи с сервером');
    if (res.ok) throw new Error('Некорректный ответ сервера');
  }
  if (generation !== session) throw new DOMException('', 'AbortError');
  if (!res.ok) {
    // Proxies and HEAD responses may omit the server's own error message.
    const site = $('siteName').textContent;
    const error = new Error(data?.error || (site ? 'Ошибка сервера ' + site : 'Ошибка сервера'));
    error.status = res.status;
    error.login = path === '/api/login';
    throw error;
  }
  return data;
}

// row builds a recording button with metadata and actions appropriate to its state.
function row(item, active) {
  const button = document.createElement('button');
  button.className = 'row';
  button.innerHTML = '<span class="mp4">MP4</span><span class="copy"><strong></strong><small></small></span><svg><use href="#icon-arrow"/></svg>';
  button.querySelector('strong').textContent = item.name;
  button.querySelector('small').textContent = (active ? duration(now() - Date.parse(item.started)) : date(item.created)) + '  ·  ' + size(item.size);
  if (active) {
    const badge = document.createElement('span');
    badge.className = item.state === 'reconnecting' ? 'live retry' : 'live';
    badge.append(document.createElement('i'), states[item.state]);
    button.querySelector('.copy').prepend(badge);
    // Open live details for the selected job.
    button.onclick = () => openRecording(item.id);
  } else {
    // Offer file actions only after capture has finished.
    button.onclick = () => actions(item);
  }
  return button;
}

// renderHome updates disk usage and job status while preserving unchanged file rows.
function renderHome(s) {
  text('used', size(s.used));
  text('free', s.diskError ? '—' : size(s.free));
  text('limit', size(s.minFree));
  const low = s.diskError || s.free < s.minFree;
  $('free').classList.toggle('low', low);
  $('add').disabled = low;
  $('diskNotice').hidden = !low;
  text('diskNotice', s.diskError ? 'Диск недоступен. Запись недоступна.' : 'Мало места. Удалите файлы, чтобы начать новую запись.');
  $('activeSection').hidden = !s.active.length;
  // Refresh live durations and sizes on every poll.
  $('activeList').replaceChildren(...s.active.map(r => row(r, true)));
  const key = JSON.stringify(s.files);
  if (lastFiles !== key) {
    lastFiles = key;
    // Rebuild only the completed rows whose list has changed.
    $('fileList').replaceChildren(...s.files.map(f => row(f, false)));
    $('empty').hidden = s.files.length > 0;
    text('count', s.files.length || '');
  }
  screen('home');
}

// renderDetail updates a recording without interrupting manual scrolling through its log.
function renderDetail(r) {
  const changed = current?.id !== r.id;
  current = r;
  text('recName', r.name);
  text('source', r.url);
  $('liveState').classList.toggle('retry', r.state === 'reconnecting');
  const left = r.reconnectDeadline ? Math.ceil((Date.parse(r.reconnectDeadline) - now()) / 1000) : 0;
  text('state', states[r.state] + (left > 0 ? ' · ' + Math.floor(left / 60) + ' мин ' + pad(left % 60) + ' с' : ''));
  text('elapsed', duration(now() - Date.parse(r.started)));
  text('size', size(r.size));
  text('remaining', r.deadline ? 'Осталось ' + remainingTime(r.deadline) : 'Без ограничения');
  text('edit', r.deadline ? 'Изменить' : 'Задать таймер');
  $('stop').disabled = $('timer').disabled = r.state === 'stopping';
  const log = $('log');
  const atBottom = changed || log.scrollHeight - log.clientHeight - log.scrollTop < 10;
  screen('detail');
  const value = r.log || 'Подключение к трансляции…';
  if (value !== log.textContent) {
    log.textContent = value;
    if (atBottom) log.scrollTop = log.scrollHeight;
  }
  if (sheet.open && !$('timerForm').hidden) preview();
}

let pending;

// refresh applies only the latest status response and returns home when a recording ends.
async function refresh(background = false) {
  const token = ++sequence;
  pending = token;
  const id = detailID();
  try {
    const s = await request('/api/status');
    if (token !== sequence) return;
    authState = 'active';
    // Remember the site even when opening a recording directly.
    text('siteName', s.siteName || '');
    $('siteName').hidden = !s.siteName;
    offset = Date.parse(s.now) - Date.now();
    // Include new events and any final event for the recording currently on screen.
    const updates = s.events.filter(e => (events && !events.has(e.id)) || (e.id === id && !s.active.some(r => r.id === id)));
    // Combine simultaneous completions into one notification.
    if (updates.length) toast(updates.map(e => e.name + ' · ' + reasons[e.reason]).join(' / '));
    // Remember event IDs so the next poll skips old notifications.
    events = new Set(s.events.map(e => e.id));
    // Fetch the log only while the selected job is still active.
    if (id && s.active.some(r => r.id === id)) {
      const r = await request(recPath(id));
      if (token !== sequence) return;
      connected();
      renderDetail(r);
      return;
    }
    if (id) {
      sheet.close();
      history.replaceState(null, '', '/');
    }
    connected();
    current = undefined;
    renderHome(s);
  } catch (e) {
    if (token !== sequence || e.name === 'AbortError') return;
    if (e.status === 401) {
      if (authState !== 'confirming') return signedOut();
      return signedOut(location.protocol === 'http:'
        ? 'Не удалось сохранить сессию. Используйте HTTPS или разрешите cookie для HTTP в настройках сервера.'
        : 'Не удалось сохранить сессию. Проверьте, разрешены ли cookie в браузере.');
    }
    if (e.status === 404 && id) return home();
    // Ignore a single missed poll during navigation or download handoff.
    if (background && (!e.status || e.status >= 500)) {
      if (++failures >= 2) {
        text('connectionMessage', e.message);
        $('connection').hidden = false;
      }
    } else toast(e.message);
  } finally {
    if (pending === token) pending = undefined;
  }
}

// home replaces the detail route with the dashboard and refreshes the file list.
function home() {
  sheet.close();
  history.replaceState(null, '', '/');
  refresh();
}

// openRecording adds the selected recording to browser history before loading its details.
function openRecording(id) {
  history.pushState(null, '', '#recording/' + id);
  refresh();
}

// show opens a single panel in the shared sheet and focuses its title or first input.
function show(panel, title) {
  panelVersion++;
  for (const id of ['newForm','timerForm','actions','confirmPanel']) $(id).hidden = panel !== id;
  text('sheetTitle', title);
  sheet.querySelector('.error').textContent = '';
  if (!sheet.open) sheet.showModal();
  if (panel === 'actions' || panel === 'confirmPanel') $('sheetTitle').focus();
  else $(panel).querySelector('input')?.focus();
}

// action wraps an asynchronous form action with duplicate submission and error handling.
function action(button, fn, ...related) {
  const controls = [button, ...related];
  // Prevent a second submission until the pending request settles.
  return async event => {
    event.preventDefault();
    if (button.disabled) return;
    for (const control of controls) control.disabled = true;
    const version = panelVersion;
    const inSheet = sheet.open;
    const container = inSheet ? sheet : $('loginForm');
    container.querySelector('.error').textContent = '';
    try { await fn(); }
    catch (e) {
      if (e.name === 'AbortError') return;
      if (e.status === 401 && !e.login) return signedOut();
      if (inSheet && (!sheet.open || version !== panelVersion)) return;
      if (inSheet || e.login || !$('auth').hidden) container.querySelector('.error').textContent = e.message;
      else toast(e.message);
    } finally {
      for (const control of controls) control.disabled = false;
    }
  };
}

// confirmAction asks for confirmation with initial focus on the dialog title.
function confirmAction(title, question, label, fn) {
  text('question', question);
  text('confirm', label);
  // Keep the confirmation open if the operation fails.
  $('confirm').onclick = action($('confirm'), async () => {
    const version = panelVersion;
    await fn();
    if (sheet.open && version === panelVersion) home();
  });
  show('confirmPanel', title);
}

// actions offers download and confirmed deletion for one completed recording.
async function actions(file) {
  const link = $('download');
  const path = filePath(file.name);
  link.removeAttribute('href');
  link.setAttribute('aria-disabled', 'true');
  // Ask before permanently removing the selected recording.
  $('delete').onclick = () => confirmAction('Удалить запись?', '«' + file.name + '» будет удалена с диска без возможности восстановления.', 'Удалить',
    // Send the deletion only after confirmation.
    () => request(filePath(file.name), 'DELETE'));
  show('actions', file.name);
  const version = panelVersion;
  // Resolve access before the tap so Safari follows a normal link in the user gesture.
  try {
    await request(path, 'HEAD');
    if (!sheet.open || version !== panelVersion) return;
    link.href = path;
    link.removeAttribute('aria-disabled');
  } catch (e) {
    if (!sheet.open || version !== panelVersion || e.name === 'AbortError') return;
    if (e.status === 401) return signedOut();
    sheet.querySelector('.error').textContent = e.status === 404 ? 'Запись не найдена' : e.message;
  }
}

const login = $('loginForm');
// Clear accepted credentials while the first status request verifies the session cookie.
login.onsubmit = action(login.querySelector('button'), async () => {
  await request('/api/login', 'POST', Object.fromEntries(new FormData(login)));
  session++;
  authState = 'confirming';
  login.reset();
  screen('loading');
  await refresh();
});
// Share the pending logout across both bars if polling recovers mid-request.
$('logout').onclick = $('connectionLogout').onclick = action($('logout'), async () => {
  await request('/api/logout', 'POST');
  signedOut();
}, $('connectionLogout'));
// Dismiss the sheet without blocking native downloads.
$('dismiss').onclick = $('cancel').onclick = () => sheet.close();
// Leave the link intact until the browser has started the native navigation.
$('download').onclick = () => {
  if (!$('download').hasAttribute('href')) return;
  const version = panelVersion;
  // Avoid closing a different panel if the browser delays the callback.
  setTimeout(() => {
    if (version === panelVersion) sheet.close();
  }, 0);
};
// Close on a backdrop tap above the mobile sheet.
sheet.onclick = e => {
  if (e.target === sheet && e.clientY < sheet.getBoundingClientRect().top) sheet.close();
};
$('back').onclick = home;
const form = $('newForm');
const urlInput = $('streamURL'), recentList = $('recentList'), recentToggle = $('recentToggle');
let recent = [], selected = -1;

// displayRecent renders literal URLs and keeps the popup and accessibility state in sync.
function displayRecent(urls = []) {
  selected = -1;
  urlInput.removeAttribute('aria-activedescendant');
  recentList.hidden = !urls.length;
  for (const control of [urlInput, recentToggle]) control.setAttribute('aria-expanded', String(!recentList.hidden));
  // Each option fills only the URL, leaving the filename and timer untouched.
  recentList.replaceChildren(...urls.map((url, i) => {
    const option = document.createElement('div');
    option.id = 'recent-' + i;
    option.setAttribute('role', 'option');
    option.textContent = url;
    // Keep focus on the input during mouse selection.
    option.onmousedown = e => e.preventDefault();
    // A tap selects the full URL even if the visible text was shortened.
    option.onclick = () => {
      urlInput.value = url;
      displayRecent();
      urlInput.focus();
    };
    return option;
  }));
  recentList.scrollTop = 0;
}

// clearRecent discards the client copy without changing the editable URL.
function clearRecent() {
  recent = [];
  recentToggle.hidden = true;
  displayRecent();
}

// filterRecent matches any part of the URL without modifying the submitted value.
function filterRecent() {
  const query = urlInput.value.toLowerCase();
  // Preserve the server's most-recent-first order.
  displayRecent(recent.filter(url => url.toLowerCase().includes(query)));
}

// The arrow always offers the full list, even after a selection.
recentToggle.onclick = () => {
  urlInput.focus();
  displayRecent(recentList.hidden ? recent : []);
};
urlInput.oninput = filterRecent;
// Closing the popup with Escape must leave the parent dialog open.
urlInput.onkeydown = e => {
  if (e.isComposing) return;
  if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
    if (recentList.hidden) displayRecent(recent);
    const items = recentList.children;
    if (!items.length) return;
    e.preventDefault();
    items[selected]?.setAttribute('aria-selected', 'false');
    selected = e.key === 'ArrowDown' ? (selected + 1) % items.length : (selected <= 0 ? items.length : selected) - 1;
    const item = items[selected];
    item.setAttribute('aria-selected', 'true');
    urlInput.setAttribute('aria-activedescendant', item.id);
    item.scrollIntoView({block: 'nearest'});
  } else if (e.key === 'Enter' && selected >= 0) {
    e.preventDefault();
    recentList.children[selected].click();
  } else if (e.key === 'Escape' && !recentList.hidden) {
    e.preventDefault();
    displayRecent();
  } else if (e.key === 'Tab') displayRecent();
};
// dismissRecent closes suggestions on outside taps and focus changes from mobile keyboards or validation.
function dismissRecent(e) {
  if (!recentList.hidden && !$('urlCombo').contains(e.target)) displayRecent();
}
document.addEventListener('pointerdown', dismissRecent);
document.addEventListener('focusin', dismissRecent);
// A delayed close event must not clear a newly reopened form.
sheet.onclose = () => { if (!sheet.open) clearRecent(); };

// Fetch fresh history without blocking manual entry or overwriting an unsent draft.
$('add').onclick = async () => {
  clearRecent();
  show('newForm', 'Новая запись');
  const version = panelVersion;
  try {
    const urls = await request('/api/recent');
    if (!sheet.open || version !== panelVersion) return;
    recent = urls;
    recentToggle.hidden = !recent.length;
    if (urlInput.value && document.activeElement === urlInput) filterRecent();
  } catch (e) {
    // History is optional, but an expired session still requires sign-in.
    if (e.status === 401 && sheet.open && version === panelVersion) signedOut();
  }
};
// Keep form data available if the server rejects the name or URL.
form.onsubmit = action(form.querySelector('.primary'), async () => {
  const data = Object.fromEntries(new FormData(form));
  data.name = data.name.trim();
  data.minutes = data.minutes ? Number(data.minutes) : null;
  if (!/^https?:\/\//i.test(data.url)) throw new Error('Укажите ссылку HTTP или HTTPS');
  if (!data.name || /[\\/]|^\.|\.mp4$/i.test(data.name)) throw new Error('Введите имя без пути и расширения .mp4');
  const version = panelVersion;
  const recording = await request('/api/recordings', 'POST', data);
  if (!sheet.open || version !== panelVersion) return;
  form.reset();
  sheet.close();
  openRecording(recording.id);
});

const timer = $('timerForm');

// preview compares the current deadline with a new interval starting now.
function preview() {
  const n = timer.elements.minutes.valueAsNumber;
  text('currentTimer', current.deadline ? 'Сейчас остановка в ' + stopTime(current.deadline) + ' · осталось ' + remainingTime(current.deadline) : 'Сейчас запись без ограничения');
  text('preview', n > 0 && timer.checkValidity() ? 'Новое время остановки — ' + stopTime(now() + n * 60000) : '');
  $('clearTimer').hidden = !current.deadline;
}
// Start each timer edit with a fresh remaining-time interval.
$('timer').onclick = () => {
  timer.reset();
  preview();
  show('timerForm', 'Таймер записи');
};
timer.oninput = preview;

// saveTimer sets the remaining minutes or removes the deadline when passed null.
async function saveTimer(minutes) {
  const version = panelVersion;
  await request(recPath(current.id) + '/timer', 'PUT', {minutes});
  if (!sheet.open || version !== panelVersion) return;
  sheet.close();
  await refresh();
}
const applyTimer = timer.querySelector('button');
const clearTimer = $('clearTimer');
// Both actions share a single pending request until the server confirms the deadline.
timer.onsubmit = action(applyTimer, () => saveTimer(timer.elements.minutes.valueAsNumber), clearTimer);
// Send explicit null to remove the deadline.
clearTimer.onclick = action(clearTimer, () => saveTimer(null), applyTimer);
// Capture the intended recording before requesting confirmation.
$('stop').onclick = () => {
  const r = current;
  confirmAction('Остановить запись?', '«' + r.name + '» сохранится на диске, если данные уже получены.', 'Остановить',
    // Invalidate any in-flight status response before the job disappears.
    () => {
      sequence++;
      return request(recPath(r.id) + '/stop', 'POST');
    });
};
// Dismiss stale dialogs when navigating through browser history.
window.onpopstate = () => { sheet.close(); refresh(); };

// poll skips hidden tabs, inactive sessions and overlapping refresh requests.
function poll() { if (!pending && !$('confirm').disabled && !document.hidden && authState !== 'signedOut') refresh(true); }
document.addEventListener('visibilitychange', poll);
setInterval(poll, 5000);
refresh();
