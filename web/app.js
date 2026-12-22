'use strict';

const cases = [
  {
    id: 'google', name: 'A Google cluster', dir: 'examples/google-2011/', history: 'history.jsonl.gz', policy: 'policy.yaml',
    about: 'Real data: 12,583 machines over 29 days in May 2011. Machines leave this cluster all the time, and most of them are back within half an hour. How long should you wait before you repair one? The answer changes if you set the time per repair to 20 minutes.',
    source: ['Google cluster-usage traces, CC BY 4.0', 'https://github.com/trukhinyuri/repairplan/blob/main/examples/google-2011/README.md'],
  },
  {
    id: 'network', name: 'A network outage', dir: 'examples/', history: 'rack-network-blip.jsonl', start: 'twenty-percent', focus: 'rules.unreachable.for',
    about: "Simulated: 1,000 GPU nodes. Two racks lose their network for 12 minutes, and three GPUs die for real. A 20% limit doesn't help: two racks are only 4%.",
  },
  {
    id: 'recovery', name: 'A slow recovery', dir: 'examples/', history: 'slow-recovery.jsonl', start: 'twenty-percent', focus: 'limits.fleet.max',
    about: 'Simulated: 1,000 GPU nodes. 20 racks lose their network, and it comes back rack by rack. A 20% limit holds until half of the racks are back. Then it sends the nodes in the other half to repair.',
  },
  {
    id: 'check', name: 'A bad health check', dir: 'examples/', history: 'bad-check-release.jsonl', start: 'no-limits', focus: 'rules.gpu-memory.for',
    about: "Simulated: 1,000 GPU nodes. A new version of a health check reports memory errors that don't exist, and it reaches 10 more nodes every minute.",
  },
  {
    id: 'gpus', name: 'Dead GPUs', dir: 'examples/', history: 'real-gpu-failures.jsonl', start: 'one-at-a-time', focus: 'limits.fleet.max',
    about: 'Simulated: 1,000 GPU nodes. 30 GPUs die in a week, and there are no false alarms. Every hour that a limit adds is an hour with broken hardware in service.',
  },
  { id: 'own', name: 'Your cluster', start: 'twenty-percent', focus: 'rules.unreachable.for', about: 'Load the output of “kubectl get nodes -o json”. Add your past failures if you have them.' },
];

const $ = (id) => document.getElementById(id);
const number = new Intl.NumberFormat('en-US', { maximumFractionDigits: 0 });

// make builds an element. Text goes in as text, never as HTML.
function make(tag, attributes = {}, ...children) {
  const svg = ['svg', 'g', 'path', 'line', 'rect', 'text'].includes(tag);
  const e = svg ? document.createElementNS('http://www.w3.org/2000/svg', tag) : document.createElement(tag);
  for (const [k, v] of Object.entries(attributes)) e.setAttribute(k, v);
  e.append(...children.map(String));
  return e;
}

// --- The Go program in the worker ---

const worker = new Worker('worker.js');
const waiting = new Map();
let calls = 0;

function ask(call, ...args) {
  return new Promise((resolve, reject) => {
    waiting.set(++calls, { resolve, reject });
    worker.postMessage({ id: calls, call, args });
  });
}
worker.onmessage = ({ data }) => {
  if (data.error) return fail(data.error);
  const { resolve, reject } = waiting.get(data.id);
  waiting.delete(data.id);
  if (data.answer?.error) reject(new Error(data.answer.error));
  else resolve(data.answer);
};

function fail(message) {
  $('error').textContent = message;
  $('error').hidden = !message;
  if (message) $('loading').hidden = true;
}

// --- State ---

let current; // the chosen case
let answer; // the last replay
let first; // the replay before anybody touched a slider
let focus; // the setting that the second chart is about
let costs = new Map(); // what the second chart already knows

async function load(url) {
  const r = await fetch(url);
  if (!r.ok) throw new Error(`${url}: ${r.status}`);
  return new Uint8Array(await r.arrayBuffer());
}

async function choose(chosen) {
  current = chosen;
  for (const b of $('cases').children) b.setAttribute('aria-pressed', b.dataset.id === chosen.id);
  $('about').textContent = `${chosen.about} `;
  if (chosen.source) $('about').append('Source: ', make('a', { href: chosen.source[1] }, chosen.source[0]));
  $('own').hidden = chosen.id !== 'own';
  $('start').hidden = !chosen.start;
  if (chosen.start) $('start-from').value = chosen.start;
  fail('');
  $('loading').hidden = !$('main').hidden || chosen.id === 'own';
  if (chosen.id === 'own') {
    $('main').hidden = true;
    return openOwn();
  }
  const files = await Promise.all([load(`${chosen.dir}fleet.yaml`), load(chosen.dir + chosen.history)]);
  await open(chosen, ...files);
}

async function openOwn() {
  const [fleet] = $('fleet').files;
  const [history] = $('history').files;
  if (!fleet) return;
  const chosen = current;
  const files = await Promise.all([fleet, history].map(async (f) => f && new Uint8Array(await f.arrayBuffer())));
  await open(chosen, ...files);
}

// open gives the files to the worker, unless the visitor has moved on.
async function open(chosen, fleet, history) {
  if (current !== chosen) return;
  const labels = await ask('open', fleet, history);
  if (current !== chosen) return;
  $('outage').hidden = Boolean(history);
  if (!history && !labels.length) throw new Error('These nodes have no label that splits them into groups, so there is no rack or zone to take down.');
  $('outage-label').replaceChildren(...labels.map((l) => make('option', {}, l)));
  $('outage-label').value = labels.find((l) => /rack/.test(l)) ?? labels.find((l) => /zone/.test(l)) ?? labels[0];
  await startOver();
}

// outage is what happens to the nodes if there is no history.
const outage = () => ({ label: $('outage-label').value, minutes: Number($('outage-minutes').value) });

async function startOver() {
  const chosen = current;
  const file = current.policy ? current.dir + current.policy : `examples/policies/${$('start-from').value}.yaml`;
  let policy = new TextDecoder().decode(await load(file));
  if (current !== chosen) return;
  // The examples limit repairs per "rack". Your nodes may call it something else.
  if (current.id === 'own' && $('outage-label').value) policy = policy.replace('label: rack', `label: ${$('outage-label').value}`);
  $('text').value = policy;
  first = undefined;
  focus = current.focus;
  changes = undefined;
  await edited();
}

// edited replays a new policy, history or outage. Nothing known is true any more.
async function edited() {
  version++;
  costs = new Map();
  await update();
}

// update replays the policy. Sliders move faster than a replay runs, so it
// skips the positions in between.
let changes;
let version = 0; // grows when the text or the history changes
let busy = false;
async function update(set = {}) {
  changes = { ...changes, ...set };
  if (busy) return;
  busy = true;
  let problem;
  while (changes) {
    const request = { policy: $('text').value, set: changes, outage: outage() };
    const mine = version;
    changes = undefined;
    problem = undefined;
    let next;
    try {
      next = await ask('run', JSON.stringify(request));
    } catch (e) {
      problem = e.message;
    }
    if (mine !== version || $('text').value !== request.policy) {
      changes ??= {}; // the answer is about something that is gone
    } else if (!problem) {
      answer = next;
      first ??= answer;
      $('text').value = answer.policy;
      fail('');
      show();
    }
  }
  busy = false;
  if (problem) fail(problem);
  else fillCosts();
}

// --- Sliders ---

const durations = ['0s', '1m', '2m', '5m', '10m', '15m', '20m', '30m', '45m', '1h', '2h', '4h', '8h', '12h', '24h'];
const shares = ['1%', '2%', '3%', '5%', '10%', '20%', '30%', '50%', '100%'];
const counts = ['1', '2', '3', '5', '10', '20', '50', '100', '1000'];
const minutes = (s) => [...s.matchAll(/([\d.]+)(h|m|s)/g)].reduce((sum, [, n, unit]) => sum + n * { h: 60, m: 1, s: 1 / 60 }[unit], 0);

// choices returns the positions of a slider. The current value is always one.
function choices({ name, value }) {
  const [list, size] = value.endsWith('%') ? [shares, parseInt] : /^\d+$/.test(value) ? [counts, Number] : [durations, minutes];
  const all = name.endsWith('.repair') || name === 'breaker.window' ? list.filter((v) => v !== '0s') : list;
  return [...new Set([...all, value])].sort((a, b) => size(a) - size(b));
}

function describe(name) {
  const [, group, field] = name.match(/^(.*)\.(\w+)$/);
  const words = { for: 'wait before a repair', repair: 'time per repair', max: 'nodes allowed at once', healthyFor: 'count a node until it has been healthy for' };
  const breaker = { max: 'repairs before it trips', window: 'counted over', resetAfter: 'time until a person resets it' };
  if (group === 'breaker') return ['Breaker: stop everything', breaker[field]];
  if (group === 'limits.fleet') return ['Limit for the whole fleet', words[field]];
  if (group.startsWith('limits.')) return [`Limit per ${group.slice(7)}`, words[field]];
  return [`Rule ${group.slice(6)}`, words[field]];
}

function showSliders() {
  const names = answer.settings.map((s) => s.name).join();
  if ($('sliders').dataset.names !== names) { // the policy has other parts now
    $('sliders').dataset.names = names;
    $('sliders').replaceChildren();
    let last;
    for (const { name } of answer.settings) {
      const [group, label] = describe(name);
      if (group !== last) $('sliders').append(make('h2', {}, group));
      last = group;
      const row = make('label', { class: 'slider' }, '');
      const input = make('input', { type: 'range', min: 0 });
      row.append(make('span', {}, label), make('output'), input);
      row.dataset.name = name;
      input.addEventListener('input', () => {
        focus = name;
        update({ [name]: row.choices[input.value] });
      });
      $('sliders').append(row);
    }
  }
  for (const row of $('sliders').querySelectorAll('.slider')) {
    const setting = answer.settings.find((s) => s.name === row.dataset.name);
    row.choices = choices(setting);
    const input = row.querySelector('input');
    input.max = row.choices.length - 1;
    if (!changes?.[setting.name]) input.value = row.choices.indexOf(setting.value);
    input.setAttribute('aria-valuetext', setting.value);
    row.querySelector('output').textContent = setting.value;
  }
}

// --- Results ---

const hours = (seconds) => seconds / 3600;

function wait(seconds) {
  if (seconds < 60) return `${number.format(seconds)}s`;
  if (seconds < 3600) return `${number.format(seconds / 60)}m`;
  return `${(seconds / 3600).toFixed(seconds < 36000 ? 1 : 0)}h`;
}

function show() {
  $('main').hidden = false;
  $('loading').hidden = true;
  showSliders();
  const r = answer.result;
  const tile = (name, value, note, before) => {
    const div = make('div');
    const changed = before !== undefined && before !== value ? `at the start: ${before}` : '';
    div.append(make('dt', {}, name), make('dd', { class: 'value' }, value), make('dd', { class: 'note' }, note || changed));
    return div;
  };
  const share = (a) => (a.repairs ? `${Math.round((100 * a.result.not_needed) / a.repairs)}% of the repairs` : '');
  $('tiles').replaceChildren(
    tile('Node-hours lost', number.format(hours(r.lost_seconds)), '', number.format(hours(first.result.lost_seconds))),
    tile('Repairs', number.format(answer.repairs), '', number.format(first.repairs)),
    tile('Not needed', number.format(r.not_needed), share(answer)),
    tile('Most in repair', number.format(r.fleet_peak.out), `${((100 * r.fleet_peak.out) / r.nodes).toFixed(1)}% of all nodes`),
    tile('Longest wait', wait(r.longest_wait_seconds), r.waiting.length ? `${r.waiting.length} still waiting at the end` : 'for a limit to allow the repair'),
  );
  $('verdict').replaceChildren();
  if (answer.expects) {
    const ok = answer.failures.length === 0;
    $('verdict').append(
      make('b', { class: ok ? 'pass' : 'fail' }, ok ? '✓ PASS ' : '✕ FAIL '),
      ok ? 'The policy meets its expectations.' : answer.failures.join('. '),
    );
  }
  if (r.breaker_trips.length) $('verdict').append(make('div', {}, `The breaker stopped all repairs at ${r.breaker_trips.map(clock).join(', ')}.`));
  $('notes').replaceChildren(...answer.warnings.map((w) => make('li', {}, w)));
  drawTimeline();
  showRepairs();
}

const clock = (t) => new Date(t).toISOString().slice(0, 16).replace('T', ' ');

function table(target, header, rows) {
  const line = (tag, cells) => { const tr = make('tr'); tr.append(...cells.map((c) => make(tag, {}, c))); return tr; };
  target.replaceChildren(line('th', header), ...rows.map((r) => line('td', r)));
}

function showRepairs() {
  const list = answer.result.removals;
  $('repairs-title').textContent = answer.repairs > list.length ? `The first ${list.length} of ${number.format(answer.repairs)} repairs` : `All ${list.length} repairs`;
  table($('repairs'), ['Time (UTC)', 'Node', 'Rule', 'Check', ''], list.map((x) => {
    const back = x.back_after_seconds === undefined ? '' : `not needed: back after ${wait(x.back_after_seconds)}`;
    return [clock(x.time), x.node, x.rule, x.check, x.node_broken === false ? 'not needed: the node was healthy' : back];
  }));
}

// --- Charts ---

const height = 220;
const edge = { left: 46, right: 8, top: 22, bottom: 26 };

// niceTop returns a round number at or above the highest value. The axis has
// four steps, so it divides by four.
function niceTop(highest) {
  const unit = 10 ** Math.floor(Math.log10(Math.max(highest, 1)));
  return [1, 1.2, 1.6, 2, 2.4, 3.2, 4, 6, 8, 10, 12].map((n) => Math.round(n * unit)).find((n) => n >= highest && n % 4 === 0);
}

function canvas(target, highest, label) {
  const width = Math.max(target.clientWidth, 280);
  const top = Math.max(niceTop(highest), 4);
  const svg = make('svg', { viewBox: `0 0 ${width} ${height}`, role: 'img', 'aria-label': label });
  const y = (v) => height - edge.bottom - (v / top) * (height - edge.top - edge.bottom);
  for (let i = 0; i <= 4; i++) {
    const v = (top * i) / 4;
    svg.append(
      make('line', { x1: edge.left, x2: width - edge.right, y1: y(v), y2: y(v), class: i ? 'grid' : 'zero' }),
      make('text', { x: edge.left - 8, y: y(v) + 4, 'text-anchor': 'end' }, top >= 10000 ? (v ? `${v / 1000}K` : '0') : number.format(v)),
    );
  }
  return { svg, width, y };
}

function tooltip(event, text) {
  const tip = $('tooltip');
  tip.hidden = !text;
  if (!text) return;
  tip.textContent = text;
  const left = event.clientX + 14;
  tip.style.left = `${left + tip.offsetWidth > innerWidth ? event.clientX - tip.offsetWidth - 14 : left}px`;
  tip.style.top = `${event.clientY + 14}px`;
}

function drawTimeline() {
  const { out, sick } = answer.timeline;
  const total = out.map((n, i) => n + sick[i]);
  const highest = Math.max(...total);
  const { svg, width, y } = canvas($('timeline'), highest, `At most ${highest} nodes were in repair or sick at the same time`);
  const x = (i) => edge.left + (i / out.length) * (width - edge.left - edge.right);
  // Steps, not slopes: a node is in repair or it is not.
  const steps = (values) => values.map((v, i) => `${x(i).toFixed(1)},${y(v).toFixed(1)} ${x(i + 1).toFixed(1)},${y(v).toFixed(1)}`);
  const under = steps(out);
  svg.append(
    make('path', { class: 'repair-area', d: `M${x(0)},${y(0)} L${under.join(' ')} L${x(out.length)},${y(0)} Z` }),
    make('path', { class: 'sick-area', d: `M${steps(total).join(' ')} L${under.flatMap((s) => s.split(' ')).reverse().join(' ')} Z` }),
  );
  const from = Date.parse(answer.result.from);
  const length = Date.parse(answer.result.to) - from;
  const days = length > 3 * 864e5;
  const label = (share) => clock(from + share * length).slice(...(days ? [5, 10] : [11, 16]));
  for (const share of width > 500 ? [0, 0.25, 0.5, 0.75, 1] : [0, 0.5, 1]) {
    svg.append(make('text', { x: x(share * out.length), y: height - 8, 'text-anchor': share === 0 ? 'start' : share === 1 ? 'end' : 'middle' }, label(share)));
  }
  const cursor = make('line', { class: 'cursor', y1: edge.top, y2: height - edge.bottom, visibility: 'hidden' });
  svg.append(cursor);
  svg.addEventListener('pointermove', (e) => {
    const box = svg.getBoundingClientRect();
    const i = Math.floor((((e.clientX - box.left) * width) / box.width - edge.left) / (x(1) - x(0)));
    const inside = i >= 0 && i < out.length;
    cursor.setAttribute('visibility', inside ? 'visible' : 'hidden');
    cursor.setAttribute('x1', x(i));
    cursor.setAttribute('x2', x(i));
    tooltip(e, inside && `${clock(from + ((i + 0.5) / out.length) * length)}\n${out[i]} in repair\n${sick[i]} sick, still in service`);
  });
  svg.addEventListener('pointerleave', (e) => { cursor.setAttribute('visibility', 'hidden'); tooltip(e); });
  $('timeline').replaceChildren(svg);
}

// --- The cost of every position of one slider ---

// costKey changes only if another setting changes.
const costKey = (name, value) => [name, value, ...answer.settings.filter((s) => s.name !== name).map((s) => s.value)].join('|');

let round = 0;
async function fillCosts() {
  const mine = ++round;
  if (!answer) return;
  focus = answer.settings.some((s) => s.name === focus) ? focus : answer.settings[0].name;
  const setting = answer.settings.find((s) => s.name === focus);
  const policy = $('text').value;
  const known = costs;
  drawCosts(setting);
  for (const value of choices(setting)) {
    const key = costKey(focus, value);
    if (known.has(key)) continue;
    try {
      const { result } = await ask('run', JSON.stringify({ policy, set: { [focus]: value }, outage: outage() }));
      known.set(key, result);
    } catch {
      known.set(key, null); // this value makes no valid policy
    }
    if (mine !== round || busy) return; // a slider moved
    drawCosts(setting);
  }
}

function drawCosts(setting) {
  const [group, words] = describe(setting.name);
  $('cost-title').textContent = `Node-hours lost by “${words}” (${group.toLowerCase()})`;
  const values = choices(setting);
  const results = values.map((v) => costs.get(costKey(setting.name, v)));
  const known = results.filter(Boolean);
  const highest = Math.max(0, ...known.map((r) => hours(r.lost_seconds)));
  const { svg, width, y } = canvas($('cost'), highest, 'Node-hours lost for each value of the setting');
  const slot = (width - edge.left - edge.right) / values.length;
  const bar = Math.min(24, slot - 6);
  const lowest = Math.min(...known.map((r) => r.lost_seconds));
  values.forEach((value, i) => {
    const r = results[i];
    const x = edge.left + i * slot;
    const column = make('g', { class: value === setting.value ? 'column chosen' : 'column' });
    column.append(make('rect', { class: 'hit', x, y: edge.top - 18, width: slot, height: height - edge.top + 14, rx: 6 }));
    if (slot > 34 || i % 2 === 0) column.append(make('text', { class: 'tick', x: x + slot / 2, y: height - 8, 'text-anchor': 'middle' }, value));
    if (r) {
      const repair = hours(r.in_repair_seconds);
      const lost = hours(r.lost_seconds);
      const left = x + (slot - bar) / 2;
      const gap = repair > 0 && lost > repair ? 2 : 0;
      column.append(
        make('rect', { class: 'repair-area', x: left, width: bar, y: y(repair), height: y(0) - y(repair) }),
        make('rect', { class: 'sick-area', x: left, width: bar, y: y(lost), height: Math.max(0, y(repair) - y(lost) - gap) }),
      );
      if (r.lost_seconds === lowest || value === setting.value) {
        column.append(make('text', { class: 'strong', x: x + slot / 2, y: y(lost) - 6, 'text-anchor': 'middle' }, number.format(lost)));
      }
      column.addEventListener('pointermove', (e) => tooltip(e, `${value}: ${number.format(lost)} node-hours lost\n${number.format(repair)} in repair\n${number.format(lost - repair)} sick, still in service`));
      column.addEventListener('pointerleave', (e) => tooltip(e));
      column.addEventListener('click', () => update({ [setting.name]: value }));
    }
    svg.append(column);
  });
  $('cost').replaceChildren(svg);
  table($('cost-table'), [words, 'Node-hours lost', 'In repair', 'Sick', 'Not needed'], values.flatMap((v, i) => (results[i] ? [[
    v, ...[results[i].lost_seconds, results[i].in_repair_seconds, results[i].sick_seconds].map((s) => number.format(hours(s))), number.format(results[i].not_needed),
  ]] : [])));
}

// --- Start ---

const attempt = (f) => () => f().catch((e) => fail(e.message));
for (const c of cases) {
  const b = make('button', { type: 'button' }, c.name);
  b.dataset.id = c.id;
  b.addEventListener('click', attempt(() => choose(c)));
  $('cases').append(b);
}
$('fleet').addEventListener('change', attempt(openOwn));
$('history').addEventListener('change', attempt(openOwn));
for (const id of ['start-from', 'outage-label', 'outage-minutes']) $(id).addEventListener('change', attempt(startOver));
let typing;
$('text').addEventListener('input', () => {
  clearTimeout(typing);
  typing = setTimeout(edited, 400);
});
$('copy').addEventListener('click', async () => {
  await navigator.clipboard.writeText($('text').value);
  $('copy').textContent = 'Copied';
  setTimeout(() => { $('copy').textContent = 'Copy'; }, 1500);
});
let resizing;
addEventListener('resize', () => {
  clearTimeout(resizing);
  resizing = setTimeout(() => {
    if (!answer) return;
    drawTimeline();
    drawCosts(answer.settings.find((s) => s.name === focus));
  }, 150);
});
attempt(() => choose(cases.find((c) => `#${c.id}` === location.hash) ?? cases[0]))();
