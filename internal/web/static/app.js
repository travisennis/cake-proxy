'use strict';

/* ------------------------------------------------------------------ state */

const state = {
  summaries: [],
  selectedId: null,
  exchange: null,
  comparison: null,
  comparisonError: '',
  baselineChoice: '',
  detailSig: '',
  liveCursor: 0,
  selectionToken: 0,
  config: null,
  paused: false,
  polling: false,
  filter: '',
  tab: 'messages',
  follow: true,
};

const TABS = [
  ['messages', 'Messages'],
  ['compare', 'Compare'],
  ['response', 'Response'],
  ['request', 'Request body'],
  ['raw', 'Response body'],
  ['events', 'Events'],
  ['headers', 'Headers'],
];

/* ------------------------------------------------------------------ dom */

const $ = (id) => document.getElementById(id);

function el(tag, attrs, ...children) {
  const node = document.createElement(tag);
  if (attrs) {
    for (const [key, value] of Object.entries(attrs)) {
      if (value === null || value === undefined || value === false) continue;
      if (key === 'class') {
        node.className = value;
      } else if (key === 'dataset') {
        Object.assign(node.dataset, value);
      } else if (key.startsWith('on') && typeof value === 'function') {
        node.addEventListener(key.slice(2), value);
      } else {
        node.setAttribute(key, value === true ? '' : String(value));
      }
    }
  }
  appendChildren(node, children);
  return node;
}

function appendChildren(node, children) {
  for (const child of children.flat(Infinity)) {
    if (child === null || child === undefined || child === false) continue;
    node.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
}

/* ------------------------------------------------------------------ boot */

async function boot() {
  try {
    state.config = await fetchJSON('/api/config');
    if (state.config) {
      $('upstream').textContent = state.config.upstream || '';
      $('upstream').title = state.config.upstream || '';
    }
  } catch {
    /* the list poll reports the connection state */
  }

  const id = idFromHash();
  if (id) state.selectedId = id;

  $('filter').addEventListener('input', (event) => {
    state.filter = event.target.value;
    renderList();
  });

  $('pause').addEventListener('click', () => {
    state.paused = !state.paused;
    $('pause').textContent = state.paused ? 'Resume' : 'Pause';
    $('pause').classList.toggle('active', state.paused);
    if (!state.paused) poll();
  });

  $('clear').addEventListener('click', clearAll);
  window.addEventListener('popstate', () => {
    const next = idFromHash();
    if (next && next !== state.selectedId) select(next, false);
    if (!next) clearSelection();
  });

  document.addEventListener('keydown', (event) => {
    if (event.key === '/' && document.activeElement !== $('filter')) {
      event.preventDefault();
      $('filter').focus();
    } else if (event.key === 'Escape' && document.activeElement === $('filter')) {
      $('filter').value = '';
      state.filter = '';
      renderList();
      $('filter').blur();
    }
  });

  renderEmpty($('detail'));
  if (state.selectedId) refreshDetail();
  poll();
}

/* ------------------------------------------------------------------ polling */

async function poll() {
  if (state.paused || state.polling) return;
  state.polling = true;
  try {
    const data = await fetchJSON('/api/exchanges');
    setConnection('live', true);
    state.summaries = data.exchanges || [];
    renderList();
    if (!state.selectedId) {
      renderEmpty($('detail'));
      return;
    }

    const summary = state.summaries.find((item) => item.id === state.selectedId);
    if (!summary) {
      clearSelection('Exchange is no longer retained.');
      return;
    }
    if (state.exchange && state.exchange.state === 'in_flight') {
      await refreshLive();
    }
  } catch {
    setConnection('disconnected', false);
  } finally {
    state.polling = false;
    if (!state.paused) setTimeout(poll, 1200);
  }
}

async function refreshDetail() {
  const id = state.selectedId;
  const token = state.selectionToken;
  if (!id) return;
  const baseline = state.baselineChoice;
  let record;
  try {
    record = await fetchJSON('/api/exchanges/' + encodeURIComponent(id));
  } catch (error) {
    if (state.selectedId !== id || state.selectionToken !== token) return;
    clearSelection(String(error.message || error));
    return;
  }
  if (state.selectedId !== id || state.selectionToken !== token || state.baselineChoice !== baseline) return;

  let comparison = null;
  let comparisonError = '';
  try {
    comparison = await fetchJSON(comparisonURL(id, baseline));
  } catch (error) {
    comparisonError = String(error.message || error);
  }
  if (state.selectedId !== id || state.selectionToken !== token || state.baselineChoice !== baseline) return;

  state.exchange = record;
  state.liveCursor = record.events ? record.events.length : 0;
  state.comparison = comparison;
  state.comparisonError = comparisonError;
  const sig = [
    recordSignature(record),
    comparisonSignature(comparison),
    comparisonError,
  ].join('|');
  if (sig === state.detailSig) return;
  state.detailSig = sig;
  renderDetail();
}

async function refreshLive() {
  const id = state.selectedId;
  const token = state.selectionToken;
  const cursor = state.liveCursor;
  if (!id || !state.exchange) return;

  let live;
  try {
    live = await fetchJSON(
      '/api/exchanges/' + encodeURIComponent(id) + '/events?cursor=' + cursor,
    );
  } catch {
    if (state.selectedId !== id || state.selectionToken !== token) return;
    setConnection('disconnected', false);
    return;
  }
  if (state.selectedId !== id || state.selectionToken !== token || state.liveCursor !== cursor) return;
  if (!live || live.id !== id) return;

  const events = Array.isArray(live.events) ? live.events : [];
  const nextCursor = Number.isInteger(live.cursor) ? live.cursor : cursor + events.length;
  if (nextCursor < cursor) return;

  const record = mergeLive(state.exchange, live, events);
  state.exchange = record;
  state.liveCursor = nextCursor;
  const summaryIndex = state.summaries.findIndex((item) => item.id === id);
  if (summaryIndex >= 0) {
    state.summaries[summaryIndex] = mergeLiveSummary(state.summaries[summaryIndex], live);
  }

  if (record.state !== 'in_flight') {
    await refreshComparison();
    if (state.selectedId !== id || state.selectionToken !== token) return;
  }

  const sig = [
    recordSignature(record),
    comparisonSignature(state.comparison),
    state.comparisonError,
  ].join('|');
  if (sig !== state.detailSig) {
    state.detailSig = sig;
    renderDetail();
  }
  renderList();
}

async function refreshComparison() {
  const id = state.selectedId;
  const token = state.selectionToken;
  if (!id) return false;
  const baseline = state.baselineChoice;
  let comparison = null;
  let comparisonError = '';
  try {
    comparison = await fetchJSON(comparisonURL(id, baseline));
  } catch (error) {
    comparisonError = String(error.message || error);
  }
  if (state.selectedId !== id || state.selectionToken !== token || state.baselineChoice !== baseline) {
    return false;
  }
  const before = comparisonSignature(state.comparison) + '|' + state.comparisonError;
  state.comparison = comparison;
  state.comparisonError = comparisonError;
  return comparisonSignature(comparison) + '|' + comparisonError !== before;
}

function mergeLive(record, live, events) {
  const next = { ...record, ...live };
  next.events = [...(record.events || []), ...events];
  delete next.cursor;
  return next;
}

const SUMMARY_FIELDS = [
  'state',
  'status',
  'stream',
  'model',
  'duration_ms',
  'headers_ms',
  'ttfb_ms',
  'first_output_ms',
  'longest_gap_ms',
  'terminal_expected',
  'terminal_event',
  'usage',
  'finish_reason',
  'output_chars',
  'events_truncated',
  'events_omitted',
];

function mergeLiveSummary(summary, live) {
  const next = { ...summary };
  for (const field of SUMMARY_FIELDS) {
    if (Object.prototype.hasOwnProperty.call(live, field)) next[field] = live[field];
  }
  return next;
}

function comparisonURL(id, baseline) {
  let url = '/api/exchanges/' + encodeURIComponent(id) + '/comparison';
  if (baseline) url += '?baseline=' + encodeURIComponent(baseline);
  return url;
}

function comparisonSignature(comparison) {
  return comparison ? JSON.stringify(comparison) : '';
}

function recordSignature(record) {
  return [
    record.state,
    record.status,
    record.model || '',
    record.finish_reason || '',
    record.stream ? 1 : 0,
    record.duration_ms,
    record.headers_ms,
    record.ttfb_ms,
    record.first_output_ms,
    record.longest_gap_ms,
    record.terminal_expected || '',
    record.terminal_event || '',
    record.events ? record.events.length : 0,
    record.events_omitted || 0,
    record.events_truncated ? 1 : 0,
    (record.output_text || '').length,
    record.response_body ? 1 : 0,
    record.error || '',
    usageSignature(record.usage),
  ].join('|');
}

function setConnection(text, ok) {
  const node = $('conn');
  node.textContent = state.paused ? 'paused' : text;
  node.className = 'conn ' + (state.paused ? '' : ok ? 'ok' : 'bad');
}

/* ------------------------------------------------------------------ list */

function renderList() {
  const list = $('list');
  const scroll = list.scrollTop;
  const term = state.filter.trim().toLowerCase();

  const rows = state.summaries.filter((summary) => {
    if (!term) return true;
    return [
      summary.model,
      summary.path,
      summary.api,
      summary.status,
      summary.state,
      summary.finish_reason,
      summary.id,
    ]
      .filter(Boolean)
      .join(' ')
      .toLowerCase()
      .includes(term);
  });

  $('count').textContent = term
    ? `${rows.length}/${state.summaries.length}`
    : String(state.summaries.length);

  if (!rows.length) {
    list.replaceChildren(
      el(
        'div',
        { class: 'empty-tab list-empty' },
        state.summaries.length ? 'No request matches the filter.' : 'No requests yet.',
      ),
    );
    return;
  }
  list.replaceChildren(...rows.map(summaryRow));
  list.scrollTop = scroll;
}

function summaryRow(summary) {
  const status = statusInfo(summary);
  const selected = summary.id === state.selectedId;
  return el(
    'button',
    {
      class: 'row' + (selected ? ' selected' : ''),
      type: 'button',
      role: 'option',
      'aria-selected': selected ? 'true' : 'false',
      onclick: () => select(summary.id, true),
    },
    el(
      'div',
      { class: 'row-top' },
      el('span', { class: 'status ' + status.cls }, el('span', { class: 'dot' }), status.text),
      el('span', { class: 'badge api' }, apiLabel(summary.api)),
      summary.stream ? el('span', { class: 'badge stream' }, 'stream') : null,
      el('span', { class: 'time' }, formatTime(summary.started_at)),
    ),
    el(
      'div',
      { class: 'row-model' + (summary.model ? '' : ' empty') },
      summary.model || '(no model)',
    ),
    el('div', { class: 'row-meta' }, summaryMeta(summary)),
  );
}

function summaryMeta(summary) {
  const parts = [];
  if (summary.usage) {
    if (hasCount(summary.usage.input_tokens)) parts.push('in ' + formatCount(summary.usage.input_tokens));
    if (hasCount(summary.usage.output_tokens)) parts.push('out ' + formatCount(summary.usage.output_tokens));
    const cache = cacheUsage(summary.usage);
    if (cache) parts.push('cached ' + cache.text);
  }
  if (summary.duration_ms) parts.push(formatDuration(summary.duration_ms));
  if (summary.finish_reason) parts.push(summary.finish_reason);
  if (summary.terminal_expected && !summary.terminal_event) parts.push('terminal missing');
  if (summary.events_omitted) {
    parts.push(formatCount(summary.events_omitted) + ' events omitted');
  }
  if (!parts.length) {
    parts.push(summary.state === 'in_flight' ? 'waiting for provider' : summary.path);
  }
  return parts.join(' · ');
}

function statusInfo(record) {
  if (record.state === 'in_flight') {
    if (record.status) return { cls: statusClass(record.status), text: String(record.status) };
    return { cls: 'live', text: record.stream ? 'streaming' : 'waiting' };
  }
  if (record.state === 'canceled') {
    return record.status
      ? { cls: statusClass(record.status), text: String(record.status) }
      : { cls: 'warn', text: 'canceled' };
  }
  if (record.state === 'error') {
    return record.status
      ? { cls: statusClass(record.status), text: String(record.status) }
      : { cls: 'bad', text: 'error' };
  }
  if (record.state === 'interrupted') {
    return record.status
      ? { cls: statusClass(record.status), text: String(record.status) }
      : { cls: 'warn', text: 'interrupted' };
  }
  const code = record.status;
  if (!code) return { cls: '', text: '—' };
  return { cls: statusClass(code), text: String(code) };
}

function statusClass(code) {
  if (code < 300) return 'ok';
  if (code < 500) return 'warn';
  return 'bad';
}

/* ------------------------------------------------------------------ select */

function clearSelection(message) {
  state.selectionToken += 1;
  state.selectedId = null;
  state.exchange = null;
  state.comparison = null;
  state.comparisonError = '';
  state.baselineChoice = '';
  state.detailSig = '';
  state.liveCursor = 0;
  history.replaceState(null, '', location.pathname);
  renderList();
  renderEmpty($('detail'), message);
}

function select(id, push) {
  state.selectionToken += 1;
  state.selectedId = id;
  state.exchange = null;
  state.comparison = null;
  state.comparisonError = '';
  state.baselineChoice = '';
  state.detailSig = '';
  state.liveCursor = 0;
  if (push) history.pushState(null, '', '#/e/' + encodeURIComponent(id));
  renderList();
  $('detail').scrollTop = 0;
  $('detail').replaceChildren(el('div', { class: 'empty-tab' }, 'Loading…'));
  refreshDetail();
}

async function clearAll() {
  if (!window.confirm('Delete all captured exchanges?')) return;
  try {
    await fetchJSON('/api/exchanges', { method: 'DELETE' });
    state.summaries = [];
    clearSelection();
  } catch (error) {
    window.alert('Clear failed: ' + (error.message || error));
  }
}

/* ------------------------------------------------------------------ detail */

function renderDetail() {
  const host = $('detail');
  const record = state.exchange;
  if (!record) {
    renderEmpty(host);
    return;
  }
  const scroll = host.scrollTop;
  const atBottom = host.scrollTop + host.clientHeight >= host.scrollHeight - 48;
  const openEvents = collectOpenEvents(host);

  host.replaceChildren(detailHead(record), tabsBar(record), ...tabContent(record, openEvents));

  if (state.tab === 'events' && state.follow && atBottom && record.state === 'in_flight') {
    host.scrollTop = host.scrollHeight;
  } else {
    host.scrollTop = scroll;
  }
}

function detailHead(record) {
  const status = statusInfo(record);
  const line2 = [
    record.model || '(no model)',
    record.id,
    formatDateTime(record.started_at),
    record.duration_ms ? formatDuration(record.duration_ms) : null,
    record.headers_ms !== undefined ? 'headers ' + formatDuration(record.headers_ms) : null,
    record.ttfb_ms !== undefined ? 'first byte ' + formatDuration(record.ttfb_ms) : null,
    record.first_output_ms !== undefined ? 'first output ' + formatDuration(record.first_output_ms) : null,
    record.longest_gap_ms ? 'longest gap ' + formatDuration(record.longest_gap_ms) : null,
  ]
    .filter(Boolean)
    .join(' · ');

  const chips = [];
  if (record.usage) {
    if (hasCount(record.usage.input_tokens)) {
      chips.push(chip('input', formatCount(record.usage.input_tokens)));
    }
    if (hasCount(record.usage.output_tokens)) {
      chips.push(chip('output', formatCount(record.usage.output_tokens)));
    }
    if (hasCount(record.usage.total_tokens)) {
      chips.push(chip('total', formatCount(record.usage.total_tokens)));
    }
    if (hasCount(record.usage.reasoning_tokens)) {
      chips.push(chip('reasoning', formatCount(record.usage.reasoning_tokens)));
    }
    const cache = cacheUsage(record.usage);
    if (cache) chips.push(chip('cached', cache.text, cache.tone));
  }
  if (state.comparison && state.comparison.baseline_id) {
    chips.push(chip('baseline', shortId(state.comparison.baseline_id)));
  }
  if (state.comparison && state.comparison.cache && state.comparison.cache.drop) {
    chips.push(chip('cache drop', '-' + formatCount(state.comparison.cache.drop_tokens), 'bad'));
  }
  if (record.finish_reason) chips.push(chip('finish', record.finish_reason));
  if (record.terminal_expected) {
    if (record.terminal_event) {
      chips.push(chip('terminal', record.terminal_event));
    } else {
      chips.push(chip('terminal', 'missing: ' + record.terminal_expected, 'bad'));
    }
  }
  if (record.output_text) {
    chips.push(chip('output text', formatCount(record.output_text.length) + ' chars'));
  }
  if (record.events && record.events.length) {
    chips.push(chip('events', String(record.events.length)));
  }
  if (record.events_omitted) {
    chips.push(chip('events omitted', formatCount(record.events_omitted), 'bad'));
  } else if (record.events_truncated) {
    chips.push(chip('events', 'truncated', 'bad'));
  }
  if (record.request_body_truncated) chips.push(chip('request', 'truncated', 'bad'));
  if (record.body_truncated) chips.push(chip('capture', 'truncated', 'bad'));

  const nodes = [
    el(
      'div',
      { class: 'line1' },
      el('span', { class: 'method' }, record.method),
      el('span', { class: 'path' }, record.path + (record.query ? '?' + record.query : '')),
      el('span', { class: 'status ' + status.cls }, el('span', { class: 'dot' }), status.text),
      el('span', { class: 'badge api' }, apiLabel(record.api)),
      record.stream ? el('span', { class: 'badge stream' }, 'stream') : null,
      el('span', { class: 'badge state' }, record.state === 'in_flight' ? 'in flight' : record.state),
    ),
    el('div', { class: 'line2' }, line2),
    el('div', { class: 'line3' }, 'upstream ' + record.upstream_url),
  ];

  if (record.error) nodes.push(el('div', { class: 'banner' }, record.error));
  if (chips.length) nodes.push(el('div', { class: 'chips' }, ...chips));
  nodes.push(
    el(
      'div',
      { class: 'toolbar' },
      el(
        'button',
        {
          class: 'ghost',
          type: 'button',
          onclick: async (event) => {
            const button = event.currentTarget;
            const ok = await copyText(JSON.stringify(state.exchange, null, 2));
            button.textContent = ok ? 'Copied' : 'Copy failed';
            setTimeout(() => {
              button.textContent = 'Copy JSON';
            }, 1200);
          },
        },
        'Copy JSON',
      ),
    ),
  );

  return el('header', { class: 'detail-head' }, ...nodes);
}

function tabsBar(record) {
  const counts = {
    messages: requestItemCount(record),
    events: record.events ? record.events.length : 0,
  };
  const tabs = TABS.map(([key, label]) => {
    let text = label;
    if (key === 'messages' && counts.messages) text += ` (${counts.messages})`;
    if (key === 'events') text += ` (${counts.events})`;
    return el(
      'button',
      {
        class: 'tab' + (state.tab === key ? ' active' : ''),
        type: 'button',
        onclick: () => {
          state.tab = key;
          state.detailSig = '';
          $('detail').scrollTop = 0;
          renderDetail();
        },
      },
      text,
    );
  });

  const note =
    state.tab === 'events'
      ? el(
          'label',
          { class: 'tab-note' },
          el('input', {
            type: 'checkbox',
            checked: state.follow,
            onchange: (event) => {
              state.follow = event.target.checked;
              state.detailSig = '';
              renderDetail();
            },
          }),
          'follow',
        )
      : null;

  return el('nav', { class: 'tabs' }, ...tabs, note);
}

function tabContent(record, openEvents) {
  switch (state.tab) {
    case 'messages':
      return requestTab(record);
    case 'compare':
      return compareTab(record);
    case 'response':
      return responseTab(record);
    case 'request':
      return [rawBody(record, 'request')];
    case 'raw':
      return [rawBody(record, 'response')];
    case 'events':
      return eventsTab(record, openEvents);
    case 'headers':
      return headersTab(record);
    default:
      return requestTab(record);
  }
}

/* ------------------------------------------------------------------ compare */

function compareTab(record) {
  if (state.comparisonError) {
    return [
      el('div', { class: 'banner' }, 'Comparison unavailable: ' + state.comparisonError),
      el(
        'div',
        { class: 'compare-control' },
        el(
          'button',
          { class: 'ghost', type: 'button', onclick: () => chooseBaseline('') },
          'Use automatic baseline',
        ),
      ),
    ];
  }
  const comparison = state.comparison;
  if (!comparison) return [el('div', { class: 'empty-tab' }, 'Loading comparison…')];

  const nodes = [];
  if (comparison.notes && comparison.notes.length) {
    nodes.push(
      el(
        'div',
        { class: 'compare-notes' },
        ...comparison.notes.map((note) => el('div', {}, note)),
      ),
    );
  }
  nodes.push(baselineControl(comparison));
  nodes.push(cacheComparison(comparison.cache || {}));
  if (comparison.baseline_id) nodes.push(...promptComparison(comparison.prompt || {}));
  return nodes;
}

async function chooseBaseline(id) {
  const token = state.selectionToken;
  state.baselineChoice = id;
  state.comparison = null;
  state.comparisonError = '';
  state.detailSig = '';
  renderDetail();
  await refreshComparison();
  if (state.selectionToken !== token) return;
  state.detailSig = '';
  renderDetail();
}

function baselineControl(comparison) {
  const candidates = comparison.candidates || [];
  if (!candidates.length) {
    return el(
      'div',
      { class: 'compare-control' },
      el('span', { class: 'muted' }, 'No earlier exchange matched the same upstream, API, and model.'),
    );
  }

  const autoLabel =
    comparison.selection === 'session'
      ? 'Auto: same session (' + shortId(comparison.baseline_id) + ')'
      : 'Auto: no same-session baseline';
  const baselineSelect = el(
    'select',
    {
      class: 'baseline-select',
      'aria-label': 'Comparison baseline',
      onchange: (event) => chooseBaseline(event.target.value),
    },
    el('option', { value: '' }, autoLabel),
    ...candidates.map((candidate) =>
      el('option', { value: candidate.id }, candidateLabel(candidate)),
    ),
  );
  baselineSelect.value = state.baselineChoice || '';

  const nodes = [
    el(
      'div',
      { class: 'compare-control' },
      el('span', { class: 'compare-label' }, 'Baseline'),
      baselineSelect,
    ),
  ];
  if (comparison.baseline_id) {
    const selected = candidates.find((candidate) => candidate.id === comparison.baseline_id);
    nodes.push(
      el(
        'div',
        { class: 'compare-baseline' },
        el(
          'button',
          {
            class: 'link',
            type: 'button',
            title: comparison.baseline_id,
            onclick: () => select(comparison.baseline_id, true),
          },
          'Open baseline ' + shortId(comparison.baseline_id),
        ),
        selected ? el('span', { class: 'muted' }, baselineDetail(selected)) : null,
      ),
    );
  }
  return el('div', { class: 'compare-baseline-block' }, ...nodes);
}

function baselineDetail(candidate) {
  const parts = [formatDateTime(candidate.started_at), candidate.state];
  if (candidate.same_session) parts.push('same session');
  else if (candidate.session) parts.push('session ' + shortValue(candidate.session));
  return parts.filter(Boolean).join(' · ');
}

function candidateLabel(candidate) {
  const parts = [formatDateTime(candidate.started_at), shortId(candidate.id)];
  if (candidate.same_session) parts.push('same session');
  else if (candidate.session) parts.push('session ' + shortValue(candidate.session));
  if (candidate.state && candidate.state !== 'complete') parts.push(candidate.state);
  return parts.join(' · ');
}

function cacheComparison(cache) {
  const nodes = [
    el('div', { class: 'section-title' }, 'Cache reuse'),
    el(
      'div',
      { class: 'compare-grid' },
      compareUsageCard('Current', cache.current_usage),
      cache.baseline_usage
        ? compareUsageCard('Baseline', cache.baseline_usage)
        : el(
            'article',
            { class: 'message compare-card' },
            el('div', { class: 'message-head' }, el('span', { class: 'role' }, 'Baseline')),
            el('div', { class: 'compare-values muted' }, 'No baseline selected.'),
          ),
    ),
  ];
  if (cache.drop) {
    nodes.push(
      el(
        'div',
        { class: 'banner' },
        `Reported cache drop: ${formatCount(cache.drop_tokens)} fewer cached input tokens.`,
      ),
    );
    nodes.push(el('div', { class: 'chips' }, chip('Cause unknown', '', 'bad')));
  }
  if (cache.explanation) {
    nodes.push(el('div', { class: 'compare-explanation' }, cache.explanation));
  }
  return el('section', {}, ...nodes);
}

function compareUsageCard(label, usage) {
  const nodes = [];
  if (!usage) {
    nodes.push(el('div', { class: 'muted' }, 'No usage reported.'));
  } else {
    if (hasCount(usage.input_tokens)) {
      nodes.push(el('div', {}, 'input ' + formatCount(usage.input_tokens)));
    }
    if (hasCount(usage.output_tokens)) {
      nodes.push(el('div', {}, 'output ' + formatCount(usage.output_tokens)));
    }
    const cache = cacheUsage(usage);
    if (cache) nodes.push(el('div', {}, 'cached ' + cache.text));
  }
  return el(
    'article',
    { class: 'message compare-card' },
    el('div', { class: 'message-head' }, el('span', { class: 'role' }, label)),
    el('div', { class: 'compare-values' }, ...nodes),
  );
}

function promptComparison(prompt) {
  const nodes = [el('div', { class: 'section-title' }, 'Visible request changes')];
  if (!prompt.complete) {
    nodes.push(
      el(
        'div',
        { class: 'banner' },
        'Prompt evidence is incomplete: the request body is missing or not a JSON object for one of the exchanges.',
      ),
    );
    return nodes;
  }
  if (prompt.identical) {
    nodes.push(el('div', { class: 'muted' }, 'Visible request inputs are identical.'));
    return nodes;
  }

  const sections = prompt.sections || [];
  for (const section of sections) {
    if (section.changed) nodes.push(comparisonSection(section));
  }
  const unchanged = sections.filter((section) => section.present && !section.changed);
  if (unchanged.length) {
    nodes.push(
      el(
        'div',
        { class: 'compare-unchanged' },
        'Unchanged: ' + unchanged.map((section) => sectionLabel(section.name)).join(', '),
      ),
    );
  }
  return nodes;
}

function comparisonSection(section) {
  const chips = [];
  if (section.first_difference) {
    chips.push(chip('first difference', section.first_difference, 'warn'));
  }
  if (section.reordered) chips.push(chip('order', 'reordered', 'warn'));
  if (section.append_only) chips.push(chip('kind', 'append-only', 'good'));
  if (section.prefix_unchanged) chips.push(chip('prefix', 'unchanged', 'good'));
  chips.push(chip('items', `${section.baseline_count} -> ${section.current_count}`));

  const previews = [];
  if (section.baseline_preview) {
    previews.push(previewBlock('Baseline', section.baseline_preview));
  }
  if (section.current_preview) {
    previews.push(previewBlock('Current', section.current_preview));
  }

  return el(
    'article',
    { class: 'message compare-section' },
    el(
      'div',
      { class: 'message-head' },
      el('span', { class: 'role' }, sectionLabel(section.name)),
    ),
    el('div', { class: 'chips' }, ...chips),
    section.detail ? el('div', { class: 'compare-detail' }, section.detail) : null,
    previews.length ? el('div', { class: 'compare-previews' }, ...previews) : null,
  );
}

function previewBlock(label, value) {
  return el(
    'div',
    { class: 'compare-preview' },
    el('div', { class: 'compare-label' }, label),
    el('pre', { class: 'content' }, value),
  );
}

function sectionLabel(name) {
  switch (name) {
    case 'instructions':
      return 'Instructions';
    case 'tools':
      return 'Tools';
    case 'input':
      return 'Input';
    case 'messages':
      return 'Messages';
    default:
      return name || 'Section';
  }
}

/* ------------------------------------------------------------------ request */

function requestTab(record) {
  const body = record.request_body ? record.request_body.json : null;
  if (!body) {
    const text = record.request_body ? record.request_body.text : '';
    if (text) return [el('pre', { class: 'content' }, text)];
    return [el('div', { class: 'empty-tab' }, 'No request body captured.')];
  }

  const nodes = [];
  const shape = [];
  if (body.model) shape.push(chip('model', body.model));
  shape.push(chip('stream', body.stream ? 'yes' : 'no'));
  if (Array.isArray(body.tools)) shape.push(chip('tools', String(body.tools.length)));
  if (body.temperature !== undefined) shape.push(chip('temperature', String(body.temperature)));
  if (body.max_output_tokens !== undefined) {
    shape.push(chip('max output', String(body.max_output_tokens)));
  }
  if (body.max_tokens !== undefined) shape.push(chip('max tokens', String(body.max_tokens)));
  nodes.push(el('div', { class: 'chips' }, ...shape));

  if (record.api === 'chat_completions' || Array.isArray(body.messages)) {
    if (Array.isArray(body.messages)) {
      nodes.push(
        el('div', { class: 'section-title' }, `Messages (${body.messages.length})`),
        ...body.messages.map(chatMessageCard),
      );
    }
  } else if (record.api === 'responses' || body.input !== undefined) {
    if (body.instructions) {
      nodes.push(
        el('div', { class: 'section-title' }, 'Instructions'),
        messageCard('system', body.instructions),
      );
    }
    if (typeof body.input === 'string') {
      nodes.push(
        el('div', { class: 'section-title' }, 'Input'),
        messageCard('user', body.input),
      );
    } else if (Array.isArray(body.input)) {
      const count = body.input.length;
      nodes.push(
        el('div', { class: 'section-title' }, `Input (${count} item${count === 1 ? '' : 's'})`),
        ...body.input.map(responseItemCard),
      );
    }
  }

  const options = requestOptions(body);
  if (options) nodes.push(options);
  return nodes;
}

function requestOptions(body) {
  const keys = [
    'tool_choice',
    'parallel_tool_calls',
    'reasoning',
    'reasoning_effort',
    'text',
    'response_format',
    'top_p',
    'top_k',
    'max_output_tokens',
    'max_tokens',
    'instructions',
    'store',
    'metadata',
  ];
  const picked = {};
  for (const key of keys) {
    if (body[key] !== undefined && key !== 'instructions') picked[key] = body[key];
  }
  if (!Object.keys(picked).length) return null;
  return el(
    'details',
    { class: 'event' },
    el('summary', {}, el('span', { class: 'evname' }, 'Request options')),
    el('pre', { class: 'content' }, prettyJSON(picked)),
  );
}

function requestItemCount(record) {
  const body = record.request_body ? record.request_body.json : null;
  if (!body) return 0;
  if (Array.isArray(body.messages)) return body.messages.length;
  if (Array.isArray(body.input)) return body.input.length;
  if (body.input !== undefined) return 1;
  return 0;
}

function chatMessageCard(message) {
  if (!message || typeof message !== 'object') return rawCard('message', message);
  const extras = [];
  if (Array.isArray(message.tool_calls)) {
    for (const call of message.tool_calls) {
      const fn = call.function || {};
      extras.push(toolCallCard(fn.name, fn.arguments, call.id));
    }
  }
  if (message.function_call) {
    extras.push(
      toolCallCard(message.function_call.name, message.function_call.arguments, null),
    );
  }
  const meta = [message.name, message.tool_call_id].filter(Boolean).join(' · ');
  let content = message.content;
  if (message.refusal) {
    const parts = Array.isArray(content) ? [...content] : content ? [content] : [];
    parts.push({ type: 'refusal', refusal: message.refusal });
    content = parts;
  }
  return messageCard(message.role || 'message', content, extras, meta);
}

function responseItemCard(item) {
  if (!item || typeof item !== 'object') return rawCard('item', item);
  const type = item.type || (item.role ? 'message' : 'item');
  if (type === 'message') {
    return messageCard(item.role || 'message', item.content, [], item.id || '');
  }
  if (type === 'function_call' || type === 'custom_tool_call') {
    return toolCallCard(item.name, item.arguments || item.input, item.call_id || item.id);
  }
  if (type === 'function_call_output' || type === 'custom_tool_call_output') {
    return messageCard('tool', item.output, [], item.call_id || '');
  }
  if (type === 'reasoning') {
    const summary = Array.isArray(item.summary)
      ? item.summary.map((part) => part.text || '').join('\n')
      : '';
    return messageCard('reasoning', summary || '(encrypted reasoning)', [], item.id || '');
  }
  if (type === 'item_reference') {
    return messageCard('reference', item.id || '', []);
  }
  return rawCard(type, item);
}

/* ------------------------------------------------------------------ response */

function responseTab(record) {
  const body = record.response_body ? record.response_body.json : null;
  if (body) {
    if (record.api === 'chat_completions' || Array.isArray(body.choices)) {
      return chatResponseNodes(body);
    }
    if (record.api === 'responses' || Array.isArray(body.output)) {
      return responsesResponseNodes(body);
    }
    return [el('pre', { class: 'content' }, prettyJSON(body))];
  }

  if (record.events && record.events.length) {
    if (record.api === 'chat_completions') return chatStreamNodes(record.events);
    if (record.api === 'responses') return responsesStreamNodes(record.events);
    return [el('div', { class: 'empty-tab' }, 'Streamed events are in the Events tab.')];
  }

  if (record.response_body && record.response_body.text) {
    return [el('pre', { class: 'content' }, record.response_body.text)];
  }
  if (record.state === 'in_flight') {
    return [el('div', { class: 'empty-tab' }, 'Waiting for the provider…')];
  }
  return [el('div', { class: 'empty-tab' }, 'No response body captured.')];
}

function chatResponseNodes(body) {
  const nodes = [];
  const choices = Array.isArray(body.choices) ? body.choices : [];
  for (const [index, choice] of choices.entries()) {
    const message = choice.message || {};
    const meta = [];
    if (choices.length > 1) meta.push('choice ' + index);
    if (choice.finish_reason) meta.push(choice.finish_reason);
    if (message.reasoning_content) {
      nodes.push(messageCard('reasoning', message.reasoning_content));
    }
    const extras = [];
    for (const call of message.tool_calls || []) {
      const fn = call.function || {};
      extras.push(toolCallCard(fn.name, fn.arguments, call.id));
    }
    if (message.refusal) extras.push(messageCard('refusal', message.refusal));
    nodes.push(
      messageCard('assistant', message.content || '', extras, meta.join(' · ')),
    );
  }
  if (body.error) nodes.unshift(errorCard(body.error));
  return nodes;
}

function responsesResponseNodes(body) {
  const nodes = [];
  if (Array.isArray(body.output)) {
    for (const item of body.output) {
      nodes.push(responseItemCard(item));
    }
  }
  if (!nodes.length && body.output_text) {
    nodes.push(messageCard('assistant', body.output_text));
  }
  if (body.error) nodes.unshift(errorCard(body.error));
  return nodes;
}

function chatStreamNodes(events) {
  let text = '';
  const calls = new Map();
  for (const event of events) {
    const data = event.data;
    if (!data || typeof data !== 'object') continue;
    for (const choice of data.choices || []) {
      const delta = choice.delta || {};
      if (typeof delta.content === 'string') text += delta.content;
      if (typeof delta.refusal === 'string') text += delta.refusal;
      for (const call of delta.tool_calls || []) {
        const index = call.index === undefined ? 0 : call.index;
        if (!calls.has(index)) calls.set(index, { id: '', name: '', arguments: '' });
        const acc = calls.get(index);
        if (call.id) acc.id = call.id;
        if (call.function && call.function.name) acc.name += call.function.name;
        if (call.function && call.function.arguments) acc.arguments += call.function.arguments;
      }
    }
  }
  const extras = [];
  for (const call of calls.values()) {
    extras.push(toolCallCard(call.name, call.arguments, call.id));
  }
  if (!text && !extras.length) {
    return [el('div', { class: 'empty-tab' }, 'No assistant content yet.')];
  }
  return [messageCard('assistant', text, extras)];
}

function responsesStreamNodes(events) {
  const items = [];
  let text = '';
  let sawTextDelta = false;
  for (const event of events) {
    const data = event.data;
    if (!data || typeof data !== 'object') continue;
    const type = event.name || data.type || '';
    if (type === 'response.output_text.delta' && typeof data.delta === 'string') {
      text += data.delta;
      sawTextDelta = true;
    } else if (type === 'response.refusal.delta' && typeof data.delta === 'string') {
      text += data.delta;
      sawTextDelta = true;
    } else if (
      type === 'response.output_text.done' &&
      !sawTextDelta &&
      typeof data.text === 'string'
    ) {
      text = data.text;
    } else if (type === 'response.output_item.done' && data.item) {
      items.push(data.item);
    }
  }
  const nodes = [];
  let hasMessage = false;
  for (const item of items) {
    if (item && item.type === 'message') hasMessage = true;
    nodes.push(responseItemCard(item));
  }
  if (!hasMessage && text) nodes.push(messageCard('assistant', text));
  if (!nodes.length) {
    return [el('div', { class: 'empty-tab' }, 'No assistant content yet.')];
  }
  return nodes;
}

/* ------------------------------------------------------------------ events */

function eventsTab(record, openEvents) {
  const events = record.events || [];
  const omitted = record.events_omitted || 0;
  if (!events.length) {
    if (omitted) {
      return [
        el(
          'div',
          { class: 'banner' },
          `No events were retained; ${formatCount(omitted)} omitted by the capture cap.`,
        ),
      ];
    }
    return [
      el(
        'div',
        { class: 'empty-tab' },
        record.state === 'in_flight'
          ? 'Waiting for the first event…'
          : 'No streamed events. This response was not a server-sent stream.',
      ),
    ];
  }
  if (omitted) {
    return [
      el(
        'div',
        { class: 'banner' },
        `Retained the first ${formatCount(events.length)} events; ${formatCount(omitted)} omitted by the capture cap.`,
      ),
      ...eventRows(events, openEvents),
    ];
  }
  if (record.events_truncated) {
    return [
      el('div', { class: 'banner' }, `Only the first ${events.length} events were captured.`),
      ...eventRows(events, openEvents),
    ];
  }
  return eventRows(events, openEvents);
}

function eventRows(events, openEvents) {
  return events.map((event, index) => {
    const name = event.name || 'chunk';
    return el(
      'details',
      { class: 'event', dataset: { index: String(index) }, open: openEvents.has(String(index)) },
      el(
        'summary',
        {},
        el('span', { class: 'idx' }, '#' + index),
        el('span', { class: 'evname' }, name),
        el('span', { class: 'evpreview' }, previewValue(event.data)),
      ),
      el('pre', { class: 'content' }, prettyJSON(event.data)),
    );
  });
}

function collectOpenEvents(host) {
  const open = new Set();
  host.querySelectorAll('details.event[open]').forEach((node) => {
    if (node.dataset.index !== undefined) open.add(node.dataset.index);
  });
  return open;
}

/* ------------------------------------------------------------------ headers */

function headersTab(record) {
  return [
    el('div', { class: 'section-title' }, 'Request headers'),
    headerTable(record.request_headers),
    el('div', { class: 'section-title' }, 'Response headers'),
    headerTable(record.response_headers),
  ];
}

function headerTable(headers) {
  const entries = Object.entries(headers || {}).sort(([a], [b]) => a.localeCompare(b));
  if (!entries.length) return el('div', { class: 'empty-tab' }, 'None');
  const table = el('table', { class: 'headers' });
  for (const [name, values] of entries) {
    table.append(
      el(
        'tr',
        {},
        el('td', {}, name),
        el('td', {}, Array.isArray(values) ? values.join(', ') : String(values)),
      ),
    );
  }
  return table;
}

/* ------------------------------------------------------------------ blocks */

function messageCard(role, content, extras = [], meta = '') {
  const hasContent =
    content !== null &&
    content !== undefined &&
    content !== '' &&
    !(Array.isArray(content) && content.length === 0);
  const nodes = [];
  if (hasContent || extras.length === 0) nodes.push(...contentNodes(content));
  nodes.push(...extras);
  return el(
    'article',
    { class: 'message role-' + roleClass(role) },
    el(
      'div',
      { class: 'message-head' },
      el('span', { class: 'role' }, role || 'item'),
      meta ? el('span', { class: 'message-meta' }, meta) : null,
    ),
    ...nodes,
  );
}

function contentNodes(content) {
  if (content === null || content === undefined || content === '') {
    return [el('div', { class: 'empty-tab' }, '(empty)')];
  }
  if (typeof content === 'string') {
    return [el('pre', { class: 'content' }, content)];
  }
  if (Array.isArray(content)) {
    let text = '';
    const others = [];
    for (const part of content) {
      if (typeof part === 'string') {
        text += part;
        continue;
      }
      if (!part || typeof part !== 'object') {
        text += String(part);
        continue;
      }
      const type = part.type;
      if (type === 'text' || type === 'input_text' || type === 'output_text') {
        text += part.text || '';
      } else if (type === 'refusal') {
        text += part.refusal || '';
      } else if (type === 'image_url' || type === 'input_image') {
        others.push(chip('image', imageLabel(part)));
      } else if (type === 'input_audio') {
        others.push(chip('audio', part.input_audio ? part.input_audio.format || 'input' : 'input'));
      } else {
        others.push(chip(type || 'part', ''));
      }
    }
    const nodes = [];
    if (text) nodes.push(el('pre', { class: 'content' }, text));
    if (others.length) nodes.push(el('div', { class: 'chips' }, ...others));
    return nodes.length ? nodes : [el('div', { class: 'empty-tab' }, '(empty)')];
  }
  return [el('pre', { class: 'content' }, prettyJSON(content))];
}

function toolCallCard(name, args, callId) {
  return el(
    'article',
    { class: 'toolcall' },
    el(
      'div',
      { class: 'message-head' },
      el('span', { class: 'role' }, 'tool call'),
      el('span', { class: 'toolname' }, name || '(unnamed)'),
      callId ? el('span', { class: 'message-meta' }, callId) : null,
    ),
    el('pre', { class: 'content' }, formatArguments(args)),
  );
}

function rawCard(label, value) {
  return el(
    'details',
    { class: 'event' },
    el(
      'summary',
      {},
      el('span', { class: 'evname' }, label || 'item'),
      el('span', { class: 'evpreview' }, previewValue(value)),
    ),
    el('pre', { class: 'content' }, prettyJSON(value)),
  );
}

function errorCard(error) {
  const message =
    typeof error === 'string'
      ? error
      : error && typeof error === 'object'
        ? error.message || prettyJSON(error)
        : String(error);
  return el('div', { class: 'banner' }, message);
}

function chip(label, value, tone) {
  return el(
    'span',
    { class: 'chip' + (tone ? ' ' + tone : '') },
    label,
    value !== '' ? el('b', {}, value) : null,
  );
}

function rawBody(record, which) {
  const body = which === 'request' ? record.request_body : record.response_body;
  if (!body || (!body.json && !body.text)) {
    let message = which === 'request' ? 'No request body captured.' : 'No response body captured.';
    if (which === 'response' && record.stream) message = 'Streamed response; open the Events tab.';
    return el('div', { class: 'empty-tab' }, message);
  }
  return el('pre', { class: 'content' }, body.json ? prettyJSON(body.json) : body.text);
}

/* ------------------------------------------------------------------ empty */

function renderEmpty(host, error) {
  const base = state.config ? publicBase(state.config.listen) : 'http://127.0.0.1:8787';
  const upstream = state.config ? state.config.upstream : '';
  const hasRequests = state.summaries.length > 0;
  const snippet = [
    '# ~/.config/cake/settings.toml',
    '[[models]]',
    'name = "proxied"',
    'model = "<provider-model-id>"',
    `base_url = "${base}/v1"`,
    'api_key_env = "CAKE_PROXY_TOKEN"   # any non-empty value',
    'api_type = "chat_completions"     # or "responses"',
  ].join('\n');

  const nodes = [
    el(
      'h1',
      {},
      error ? 'Exchange unavailable' : hasRequests ? 'Select a request' : 'Waiting for requests',
    ),
    el(
      'p',
      {},
      error
        ? error
        : hasRequests
          ? 'Requests appear in the list on the left. The newest is at the top.'
          : 'Point cake at this proxy and each request will appear in the list on the left.',
    ),
  ];
  if (!error && !hasRequests) {
    nodes.push(el('pre', {}, snippet));
    if (upstream) nodes.push(el('p', { class: 'muted' }, 'Upstream: ' + upstream));
  }
  host.replaceChildren(el('div', { class: 'empty' }, ...nodes));
}

/* ------------------------------------------------------------------ helpers */

function apiLabel(api) {
  if (api === 'chat_completions') return 'chat';
  if (api === 'responses') return 'responses';
  return 'other';
}

function roleClass(role) {
  const known = new Set(['system', 'developer', 'user', 'assistant', 'tool', 'function']);
  if (role === 'reasoning') return 'system';
  return known.has(role) ? role : 'other';
}

function imageLabel(part) {
  const url = part.image_url && part.image_url.url ? part.image_url.url : '';
  if (url.startsWith('data:')) return 'inline';
  if (url) {
    try {
      return new URL(url).host;
    } catch {
      return 'url';
    }
  }
  return '';
}

function formatArguments(args) {
  if (args === null || args === undefined || args === '') return '(no arguments)';
  if (typeof args !== 'string') return prettyJSON(args);
  try {
    return prettyJSON(JSON.parse(args));
  } catch {
    return args;
  }
}

function prettyJSON(value) {
  if (value === undefined) return '';
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

function previewValue(value) {
  const text = typeof value === 'string' ? value : prettyJSON(value);
  const flat = text.replace(/\s+/g, ' ').trim();
  return flat.length > 110 ? flat.slice(0, 110) + '…' : flat;
}

function hasCount(value) {
  return typeof value === 'number' && Number.isFinite(value);
}

function formatCount(value) {
  const number = Number(value) || 0;
  if (number < 1000) return String(number);
  if (number < 1000000) return (number / 1000).toFixed(number < 10000 ? 2 : 1) + 'k';
  return (number / 1000000).toFixed(2) + 'M';
}

function shortId(id) {
  if (!id) return '';
  return id.length <= 22 ? id : id.slice(0, 10) + '…' + id.slice(-8);
}

function shortValue(value) {
  if (!value) return '';
  return value.length <= 24 ? value : value.slice(0, 10) + '…' + value.slice(-8);
}

function formatPercent(part, whole) {
  if (!hasCount(part) || !hasCount(whole) || whole <= 0) return '';
  const percent = (part / whole) * 100;
  if (percent > 0 && percent < 1) return '<1%';
  return Math.round(percent) + '%';
}

function cacheUsage(usage) {
  if (!usage) return null;
  if (!hasCount(usage.cached_input_tokens)) return { text: 'unreported', tone: '' };
  const cached = usage.cached_input_tokens;
  if (!hasCount(usage.input_tokens)) {
    return { text: formatCount(cached) + ' / input unreported', tone: '' };
  }
  const input = usage.input_tokens;
  if (input <= 0) {
    return { text: formatCount(cached) + ' / ' + formatCount(input), tone: '' };
  }
  return {
    text: formatCount(cached) + ' / ' + formatCount(input) + ' (' + formatPercent(cached, input) + ')',
    tone: cached > 0 ? 'good' : '',
  };
}

function usageSignature(usage) {
  if (!usage) return '';
  return [
    usage.input_tokens,
    usage.output_tokens,
    usage.total_tokens,
    usage.cached_input_tokens,
    usage.reasoning_tokens,
  ]
    .map((value) => (hasCount(value) ? value : '-'))
    .join(',');
}

function formatDuration(ms) {
  if (ms === undefined || ms === null || ms === 0) return '';
  if (ms < 1000) return ms + 'ms';
  return (ms / 1000).toFixed(ms < 10000 ? 2 : 1) + 's';
}

function formatTime(iso) {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return '';
  return date.toLocaleTimeString([], { hour12: false });
}

function formatDateTime(iso) {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return '';
  return date.toLocaleString([], { hour12: false });
}

function publicBase(listen) {
  if (!listen) return 'http://127.0.0.1:8787';
  const index = listen.lastIndexOf(':');
  if (index < 0) return 'http://' + listen;
  const host = listen.slice(0, index).replace(/^\[|\]$/g, '');
  if (!host || host === '0.0.0.0' || host === '::') {
    return 'http://127.0.0.1' + listen.slice(index);
  }
  return 'http://' + listen;
}

function idFromHash() {
  const match = location.hash.match(/^#\/e\/([A-Za-z0-9._-]+)$/);
  return match ? match[1] : null;
}

async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text);
    return true;
  } catch {
    const area = document.createElement('textarea');
    area.value = text;
    area.style.position = 'fixed';
    area.style.opacity = '0';
    document.body.append(area);
    area.select();
    const ok = document.execCommand('copy');
    area.remove();
    return ok;
  }
}

async function fetchJSON(url, options) {
  const response = await fetch(url, {
    cache: 'no-store',
    headers: { Accept: 'application/json' },
    ...options,
  });
  if (!response.ok) {
    let message = response.statusText || 'request failed';
    try {
      const body = await response.json();
      if (body && body.error) message = body.error;
    } catch {
      /* keep the status text */
    }
    throw new Error(message);
  }
  if (response.status === 204) return null;
  return response.json();
}

boot();
