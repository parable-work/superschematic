// The console's pages (#700). They read and write through the console's
// API alone, and build every element with the DOM's own calls: each value
// is written as text, never as markup.

const WRITE_HEADER = 'X-Superschematic-Console';

// h builds an element: attrs are its attributes, and a key that begins
// with "on" its listener; each child is an element, or text.
function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key.startsWith('on')) el.addEventListener(key.slice(2), value);
    else el.setAttribute(key, value === true ? '' : String(value));
  }
  for (const child of children.flat()) {
    if (child === undefined || child === null || child === false) continue;
    el.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
  return el;
}

// api reads the API at path; a failure throws the API's error.
async function api(path, options) {
  const res = await fetch(path, options);
  const text = await res.text();
  let body;
  try {
    body = text ? JSON.parse(text) : null;
  } catch {
    throw new Error(`${res.status}: ${text}`);
  }
  if (!res.ok) throw new Error((body && body.error) || `${res.status}`);
  return body;
}

// write sends one of the console's writes, with the header that says it
// came from its own pages.
function write(path, body) {
  return api(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', [WRITE_HEADER]: 'write' },
    body: JSON.stringify(body || {}),
  });
}

const enc = encodeURIComponent;
const main = () => document.getElementById('main');
let environment = null;
// stop ends the current page's polling when the page changes.
let stop = () => {};

function show(...children) {
  main().replaceChildren(...children.flat().filter(Boolean));
}

function notice(text, error) {
  return h('div', { class: error ? 'notice error' : 'notice' }, text);
}

function link(href, text) {
  return h('a', { href }, text);
}

function table(headers, rows) {
  return h('div', { class: 'table-wrap' },
    h('table', {},
      h('thead', {}, h('tr', {}, headers.map((x) => (x instanceof Node ? h('th', {}, x) : h('th', {}, x))))),
      h('tbody', {}, rows.length ? rows : [h('tr', {}, h('td', { colspan: headers.length, class: 'null' }, 'none'))])));
}

function facts(pairs) {
  return h('dl', { class: 'facts' }, pairs.filter(([, v]) => v !== undefined && v !== '' && v !== null)
    .flatMap(([k, v]) => [h('dt', {}, k), h('dd', {}, v)]));
}

// route reads the page from the hash: its path's parts and its query.
function route() {
  const hash = location.hash.replace(/^#/, '') || '/';
  const [path, query] = hash.split('?');
  return { parts: path.split('/').filter(Boolean).map(decodeURIComponent), query: new URLSearchParams(query || '') };
}

function go(parts, query) {
  const q = query && query.toString();
  location.hash = '#/' + parts.map(enc).join('/') + (q ? '?' + q : '');
}

// cell writes one value of a row: a masked column's as a mark, never its
// value, a null as null, and anything else as its JSON text.
function cell(value, column) {
  if (value === null || value === undefined) return h('td', { class: 'null' }, 'null');
  if (value && typeof value === 'object' && value.masked === true && !Array.isArray(value)) {
    return h('td', { class: 'masked', title: column && column.encrypted ? 'Encrypted<T>: masked' : 'secret: masked' }, '•••••• masked');
  }
  const text = typeof value === 'string' ? value : JSON.stringify(value);
  const td = h('td', {}, text);
  if (column && column.maskedKeys && column.maskedKeys.length) {
    td.append(h('div', { class: 'masked' }, `masked: ${column.maskedKeys.join(', ')}`));
  }
  return td;
}

async function overview() {
  const env = environment;
  const deployables = table(['Deployable', 'Kind', 'Platform', 'Services', 'Calls'],
    env.deployables.map((d) => h('tr', {},
      h('td', {}, d.process ? link(`#/output/${enc(d.process)}`, d.name)
        : (['server', 'job', 'worker', 'deriver', 'app', 'site'].includes(d.kind) ? link(`#/output/${enc(d.name)}`, d.name) : d.name)),
      h('td', {}, d.kind), h('td', {}, d.platform), h('td', {}, (d.services || []).join(', ')), h('td', {}, (d.calls || []).join(', ')))));
  const databases = env.databases.map((db) => [
    h('h2', {}, `Database ${db.name} `, h('span', { class: 'muted' }, `${db.dialect} on ${db.platform} · `), link(`#/migrations/${enc(db.name)}`, 'migrations')),
    ...db.services.map((svc) => table([`${svc.name}: table`, 'Kind', 'Columns'],
      svc.tables.map((t) => h('tr', {},
        h('td', {}, link(`#/table/${enc(db.name)}/${enc(svc.name)}/${enc(t.name)}`, t.name)),
        h('td', {}, t.kind + (t.origin ? ` of ${t.origin}` : '')),
        h('td', {}, t.columns.map((c) => c.name + (c.masked ? ' (masked)' : '')).join(', ')))))),
  ]);
  const queues = table(['Queue', 'Database', 'Table', 'Workers'], env.queues.map((q) => h('tr', {},
    h('td', {}, link(`#/queue/${enc(q.service)}/${enc(q.queue)}`, `${q.service}.${q.queue}`)),
    h('td', {}, q.database), h('td', {}, q.table), h('td', {}, (q.workers || []).join(', ')))));
  const jobs = table(['Job', 'Schedule', 'Timeout', 'Retries'], env.jobs.map((j) => h('tr', {},
    h('td', {}, link(`#/job/${enc(j.name)}`, j.name)),
    h('td', {}, j.schedule ? `${j.schedule} (${j.timeZone})` : 'on demand', j.onDeploy ? ', and at each start' : ''),
    h('td', {}, `${j.timeoutSeconds}s`), h('td', {}, String(j.retries || 0)))));
  show(
    h('h1', {}, `${env.stack} · ${env.environment}`),
    facts([['Target', env.target], ['Writes', env.writes ? 'retry, drop and run' : (env.production ? 'none: production' : 'none: this console only reads')]]),
    h('h2', {}, 'Deployables'), deployables,
    databases.flat(),
    h('h2', {}, 'Queues'), queues,
    h('h2', {}, 'Jobs'), jobs,
  );
}

async function migrationsPage(name) {
  const m = await api(`/api/databases/${enc(name)}/migrations`);
  show(h('h1', {}, `Migrations of ${name}`), table(['Service', 'Current', 'Applied model', 'Build model', 'Plan', 'Updated'],
    m.services.map((s) => h('tr', {},
      h('td', {}, s.service),
      h('td', { class: s.current ? 'good' : 'bad' }, s.error ? `unread: ${s.error}` : (s.current ? 'yes' : 'no')),
      h('td', {}, (s.status && s.status.modelHash) || '—'),
      h('td', {}, s.model),
      h('td', {}, s.status && s.status.planHash ? `${s.status.planHash} (${s.status.planPhase || 'expand'})` : '—'),
      h('td', {}, (s.status && s.status.updatedAt) || '—')))));
}

function findTable(db, service, name) {
  const d = environment.databases.find((x) => x.name === db);
  const s = d && d.services.find((x) => x.name === service);
  return s && s.tables.find((x) => x.name === name);
}

// rowsView shows a page of rows with its filters, its order and its
// paging; path is the API's, and parts the page's route.
async function rowsView(title, path, parts, query, described, extra) {
  const page = await api(`${path}?${query.toString()}`);
  const columns = page.columns.map((name) => described.columns.find((c) => c.name === name) || { name });
  const nav = (change) => {
    const q = new URLSearchParams(query);
    change(q);
    go(parts, q);
  };
  const filterable = columns.filter((c) => c.filters && c.filters.length);
  const columnSelect = h('select', {}, filterable.map((c) => h('option', { value: c.name }, c.name)));
  const opSelect = h('select', {});
  const valueInput = h('input', { placeholder: 'value (in: a,b,c; isNull: true or false)', size: 32 });
  const fillOps = () => {
    const c = filterable.find((x) => x.name === columnSelect.value);
    opSelect.replaceChildren(...((c && c.filters) || []).map((op) => h('option', { value: op }, op)));
  };
  columnSelect.addEventListener('change', fillOps);
  fillOps();
  const filters = h('div', { class: 'toolbar' },
    page.filters.map((f, i) => h('span', { class: 'chip' }, `${f.column} ${f.op} ${f.value}`,
      h('button', { title: 'remove', onclick: () => nav((q) => {
        const all = q.getAll('filter');
        all.splice(i, 1);
        q.delete('filter');
        all.forEach((x) => q.append('filter', x));
        q.delete('offset');
      }) }, '×'))),
    filterable.length ? [columnSelect, opSelect, valueInput,
      h('button', { class: 'action', onclick: () => nav((q) => {
        q.append('filter', `${columnSelect.value}:${opSelect.value}:${valueInput.value}`);
        q.delete('offset');
      }) }, 'Filter')] : []);
  const header = columns.map((c) => {
    const label = c.name + (c.masked ? ' 🔒' : '');
    if (!c.sortable) return h('span', { title: c.type }, label);
    const current = page.order === c.name;
    return h('button', { class: 'sort', title: `${c.type}: order by it`, onclick: () => nav((q) => {
      q.set('order', c.name);
      if (current && !page.desc) q.set('desc', 'true'); else q.delete('desc');
      q.delete('offset');
    }) }, label + (current ? (page.desc ? ' ▼' : ' ▲') : ''));
  });
  const select = extra && extra.select;
  const rows = page.rows.map((values) => h('tr', {},
    select ? h('td', {}, select.box(values, page.columns)) : null,
    values.map((v, i) => cell(v, columns[i]))));
  const first = page.total ? page.offset + 1 : 0;
  const last = page.offset + page.rows.length;
  const paging = h('div', { class: 'toolbar' },
    h('span', { class: 'muted' }, `${first}–${last} of ${page.total}`),
    h('button', { class: 'action', disabled: page.offset === 0, onclick: () => nav((q) => q.set('offset', String(Math.max(0, page.offset - page.limit)))) }, 'Previous'),
    h('button', { class: 'action', disabled: last >= page.total, onclick: () => nav((q) => q.set('offset', String(page.offset + page.limit))) }, 'Next'));
  show(title, extra && extra.before, filters, paging,
    table(select ? [select.all(), ...header] : header, rows), extra && extra.after);
}

async function tablePage(db, service, name, query) {
  const described = findTable(db, service, name);
  if (!described) throw new Error(`no table ${service}.${name} on ${db}`);
  const masked = described.columns.filter((c) => c.masked).map((c) => c.name);
  await rowsView(
    [h('h1', {}, `${service}.${name}`), h('p', { class: 'muted' }, `${described.kind} table on ${db}`,
      masked.length ? ` · masked: ${masked.join(', ')}` : '')],
    `/api/databases/${enc(db)}/services/${enc(service)}/tables/${enc(name)}/rows`,
    ['table', db, service, name], query, described);
}

async function queuePage(service, queue, query) {
  const counts = await api(`/api/queues/${enc(service)}/${enc(queue)}`);
  const state = query.get('state') || 'dead';
  const q = environment.queues.find((x) => x.service === service && x.queue === queue);
  const described = findTable(q.database, service, q.table);
  const tabs = h('div', { class: 'tabs' }, ['ready', 'claimed', 'done', 'dead'].map((s) => h('a', {
    href: `#/queue/${enc(service)}/${enc(queue)}?state=${s}`, class: s === state ? 'current' : null,
  }, `${s === 'ready' ? 'waiting' : s} (${counts.counts[s]})`)));
  const messagesQuery = new URLSearchParams(query);
  messagesQuery.set('state', state);
  const chosen = new Set();
  let extra = { before: tabs };
  if (state === 'dead' && environment.writes) {
    const result = h('div', {});
    const act = async (op, body) => {
      if (op === 'drop' && !confirm(body.all ? `Drop every dead message of ${service}.${queue}? This deletes them.` : `Drop ${body.ids.length} dead message(s)? This deletes them.`)) return;
      try {
        const r = await write(`/api/queues/${enc(service)}/${enc(queue)}/${op}`, body);
        result.replaceChildren(notice(`${op === 'retry' ? 'Retried' : 'Dropped'} ${r.ids.length} message(s).`));
        setTimeout(render, 800);
      } catch (e) {
        result.replaceChildren(notice(e.message, true));
      }
    };
    const idAt = (columns) => columns.indexOf('id');
    extra = {
      before: tabs,
      select: {
        all: () => h('span', {}, '✓'),
        box: (values, columns) => {
          const id = values[idAt(columns)];
          return h('input', { type: 'checkbox', onchange: (e) => (e.target.checked ? chosen.add(id) : chosen.delete(id)) });
        },
      },
      after: [h('div', { class: 'toolbar' },
        h('button', { class: 'action', onclick: () => chosen.size && act('retry', { ids: [...chosen] }) }, 'Retry selected'),
        h('button', { class: 'action danger', onclick: () => chosen.size && act('drop', { ids: [...chosen] }) }, 'Drop selected'),
        h('button', { class: 'action', onclick: () => act('retry', { all: true }) }, 'Retry all'),
        h('button', { class: 'action danger', onclick: () => act('drop', { all: true }) }, 'Drop all')), result],
    };
  } else if (state === 'dead') {
    extra.after = notice('This environment is production: the console retries and drops nothing.');
  }
  await rowsView(
    [h('h1', {}, `Queue ${service}.${queue}`), facts([['Table', q.table], ['Database', q.database], ['Workers', (q.workers || []).join(', ') || 'none']])],
    `/api/queues/${enc(service)}/${enc(queue)}/messages`, ['queue', service, queue], messagesQuery, described, extra);
}

async function jobPage(name) {
  let runs;
  try {
    runs = await api(`/api/jobs/${enc(name)}/runs`);
  } catch (e) {
    // A console that runs no job, as over one binary's environment, shows
    // the job as the environment places it, and no run.
    const j = environment.jobs.find((x) => x.name === name);
    if (!j) throw e;
    return show(h('h1', {}, `Job ${name}`),
      facts([['API', j.api], ['Job', j.job], ['Schedule', j.schedule ? `${j.schedule} (${j.timeZone})` : 'on demand'],
        ['Timeout', `${j.timeoutSeconds}s`], ['Retries', String(j.retries || 0)]]),
      notice(`${e.message}: this console shows the job and runs none.`));
  }
  const result = h('div', {});
  const running = runs.running || (runs.runs[0] && runs.runs[0].outcome === 'running');
  const run = h('button', { class: 'action', disabled: running || !environment.writes, onclick: async () => {
    run.disabled = true;
    try {
      await write(`/api/jobs/${enc(name)}/run`);
      result.replaceChildren(notice('The run began; its lines are in the output.'));
      setTimeout(render, 1000);
    } catch (e) {
      result.replaceChildren(notice(e.message, true));
      run.disabled = false;
    }
  } }, running ? 'Running…' : 'Run now');
  show(h('h1', {}, `Job ${name}`),
    facts([['API', runs.api], ['Job', runs.job], ['Schedule', runs.schedule ? `${runs.schedule} (${runs.timeZone})` : 'on demand'],
      ['Timeout', `${runs.timeoutSeconds}s`], ['Retries', String(runs.retries || 0)], ['Output', link(`#/output/${enc(name)}`, 'its lines')]]),
    h('div', { class: 'toolbar' }, run, environment.writes ? null : h('span', { class: 'muted' }, environment.production ? 'production: the console runs nothing' : 'this console runs nothing')), result,
    h('h2', {}, 'Runs'),
    table(['Started', 'Trigger', 'Outcome', 'Tries', 'Finished', 'Error'], runs.runs.map((r) => h('tr', {},
      h('td', {}, r.startedAt), h('td', {}, r.trigger),
      h('td', { class: r.outcome === 'failed' ? 'bad' : (r.outcome === 'succeeded' ? 'good' : '') }, r.outcome),
      h('td', {}, String(r.tries)), h('td', {}, r.finishedAt || '—'), h('td', {}, r.error || '')))));
  if (running) {
    const t = setTimeout(render, 2000);
    stop = () => clearTimeout(t);
  }
}

function lineView(line, withProcess) {
  return h('span', { class: 'line' },
    h('span', { class: 'muted' }, line.at.slice(11, 23), ' '),
    withProcess ? h('span', { class: 'process' }, `[${line.process}] `) : null,
    line.text,
    line.traceId ? [' ', link(`#/trace/${line.traceId}`, 'trace')] : null);
}

async function outputIndex() {
  const processes = await api('/api/processes');
  show(h('h1', {}, 'Output'), table(['Process', 'Lines', 'Last line'], processes.map((p) => h('tr', {},
    h('td', {}, link(`#/output/${enc(p.process)}`, p.process)), h('td', {}, String(p.lines)), h('td', {}, p.last || '—')))));
}

async function outputPage(name) {
  const pre = h('pre', { class: 'output' });
  const first = await api(`/api/processes/${enc(name)}/output`);
  first.lines.forEach((l) => pre.append(lineView(l)));
  show(h('h1', {}, `Output of ${name}`), h('p', { class: 'muted' }, 'The last lines stack dev kept, and each new one as it comes.'), pre);
  pre.scrollTop = pre.scrollHeight;
  let next = first.next;
  let live = true;
  const poll = async () => {
    if (!live) return;
    try {
      const more = await api(`/api/processes/${enc(name)}/output?after=${next}`);
      const atEnd = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 4;
      more.lines.forEach((l) => pre.append(lineView(l)));
      next = more.next;
      if (atEnd) pre.scrollTop = pre.scrollHeight;
    } catch {
      // The next poll tries again.
    }
    if (live) t = setTimeout(poll, 1500);
  };
  let t = setTimeout(poll, 1500);
  stop = () => {
    live = false;
    clearTimeout(t);
  };
}

async function tracesPage() {
  const traces = await api('/api/traces');
  show(h('h1', {}, 'Traces'),
    h('p', { class: 'muted' }, 'Each trace whose ID a kept line carries: a server writes its request\'s trace_id in each JSON line while traces are on (OTEL_ variables in the shell that runs stack dev).'),
    table(['Trace', 'First line', 'Processes', 'Lines', 'Last'], traces.map((t) => h('tr', {},
      h('td', {}, link(`#/trace/${t.traceId}`, t.traceId)), h('td', {}, t.first.text),
      h('td', {}, t.processes.join(', ')), h('td', {}, String(t.lines)), h('td', {}, t.last)))));
}

async function tracePage(id) {
  const trace = await api(`/api/traces/${enc(id)}`);
  const pre = h('pre', { class: 'output' }, trace.lines.map((l) => lineView(l, true)));
  show(h('h1', {}, `Trace ${id}`),
    trace.link ? h('p', {}, link(trace.link, 'Open it in the trace viewer')) : null,
    h('p', { class: 'muted' }, `${trace.lines.length} line(s) of every process that carry it, in the order they were written.`), pre);
}

async function render() {
  stop();
  stop = () => {};
  const { parts, query } = route();
  try {
    switch (parts[0]) {
      case undefined: return await overview();
      case 'migrations': return await migrationsPage(parts[1]);
      case 'table': return await tablePage(parts[1], parts[2], parts[3], query);
      case 'queue': return await queuePage(parts[1], parts[2], query);
      case 'job': return await jobPage(parts[1]);
      case 'output': return await (parts[1] ? outputPage(parts[1]) : outputIndex());
      case 'traces': return await tracesPage();
      case 'trace': return await tracePage(parts[1]);
      default: return show(notice(`The console has no page ${location.hash}.`, true));
    }
  } catch (e) {
    show(notice(e.message, true));
  }
}

async function start() {
  try {
    environment = await api('/api/environment');
  } catch (e) {
    show(notice(`The console's API did not answer: ${e.message}`, true));
    return;
  }
  document.getElementById('environment').textContent = `${environment.stack} · ${environment.environment} (${environment.target})`;
  document.title = `${environment.environment} · superschematic console`;
  window.addEventListener('hashchange', render);
  render();
}

start();
