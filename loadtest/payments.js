// Load test for POST/GET /payments. Pick the scenario with SCENARIO:
//   constant     constant arrival rate of RATE creations/s for DURATION
//   ramp         arrival rate ramps from 0.25*RATE up to 2*RATE (finds the break point)
//   mixed        70% creations, 30% reads of payments created earlier
//   idempotency  RATE requests/s over a small pool of keys (almost all are replays)
// An end-to-end probe (PROBE_RATE/s) runs next to every scenario: it creates a
// payment and polls GET until it is final, so the load is not mostly polling.
// Settings come from environment variables (-e of k6); API_KEY is required.
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';

const env = (name, def) => (__ENV[name] !== undefined && __ENV[name] !== '' ? __ENV[name] : def);

const API_URL = env('API_URL', 'http://localhost:8080');
const SCENARIO = env('SCENARIO', 'constant');
const RATE = parseInt(env('RATE', '20'), 10);
const DURATION = parseInt(env('DURATION', '60'), 10); // seconds
const MAX_VUS = parseInt(env('MAX_VUS', '200'), 10);
const PROBE_RATE = parseInt(env('PROBE_RATE', '2'), 10);
const PROBE_TIMEOUT = parseInt(env('PROBE_TIMEOUT', '60'), 10); // seconds
const P95_MS = parseInt(env('P95_MS', '500'), 10);
const E2E_P95_S = parseInt(env('E2E_P95_S', '10'), 10);
const CALLBACK_URL = env('CALLBACK_URL', '');
const RUN_ID = env('RUN_ID', String(Date.now()));
const IDEM_KEYS = 200;
const API_KEY = __ENV.API_KEY;

const e2eFinal = new Trend('e2e_final_seconds', true); // create -> final state, in ms internally
const e2eTimeouts = new Counter('e2e_timeouts');
const replays = new Counter('idempotent_replays');

// 200 (replay) and 201 (created) are the expected answers to POST; GET is 200.
http.setResponseCallback(http.expectedStatuses(200, 201));

const rampStages = [0.25, 0.5, 1, 1.5, 2].map((f) => ({ target: Math.round(RATE * f), duration: `${Math.ceil(DURATION / 5)}s` }));

const arrival = (exec) => ({
  executor: 'constant-arrival-rate',
  exec,
  rate: RATE,
  timeUnit: '1s',
  duration: `${DURATION}s`,
  preAllocatedVUs: Math.min(MAX_VUS, 50),
  maxVUs: MAX_VUS,
});

const scenarios = {
  constant: { ...arrival('create') },
  ramp: {
    executor: 'ramping-arrival-rate',
    exec: 'create',
    startRate: Math.max(1, Math.round(RATE * 0.25)),
    timeUnit: '1s',
    stages: rampStages,
    preAllocatedVUs: Math.min(MAX_VUS, 50),
    maxVUs: MAX_VUS,
  },
  mixed: { ...arrival('mixed') },
  idempotency: { ...arrival('idempotent') },
};

export const options = {
  scenarios: {
    load: scenarios[SCENARIO],
    probe: {
      executor: 'constant-arrival-rate',
      exec: 'probe',
      rate: PROBE_RATE,
      timeUnit: '1s',
      // The ramp lasts DURATION too; the probe ends with the load.
      duration: `${DURATION}s`,
      preAllocatedVUs: PROBE_RATE * 30,
      maxVUs: PROBE_RATE * 40,
    },
  },
  thresholds: {
    'http_req_failed{type:load}': ['rate<0.01'],
    'http_req_duration{type:load,name:create}': [`p(95)<${P95_MS}`],
    // k6 could not start iterations (not enough VUs): the system is saturated.
    'dropped_iterations{scenario:load}': ['count==0'],
    e2e_final_seconds: [`p(95)<${E2E_P95_S * 1000}`],
    e2e_timeouts: ['count==0'],
  },
  summaryTrendStats: ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export function setup() {
  if (!SCENARIO || !scenarios[SCENARIO]) throw new Error(`unknown SCENARIO ${SCENARIO}`);
  if (!API_KEY) throw new Error('API_KEY is required (key of a merchant created with cmd/admin)');
  const res = http.get(`${API_URL}/readyz`);
  if (res.status !== 200) throw new Error(`API not ready: ${res.status}`);
}

const headers = (key) => ({
  Authorization: `Bearer ${API_KEY}`,
  'Content-Type': 'application/json',
  'Idempotency-Key': key,
});

// ~5% of the payments end in 51 cents, which the simulated provider declines.
const amount = () => (Math.random() < 0.05 ? Math.floor(Math.random() * 1000 + 1) * 100 + 51 : Math.floor(Math.random() * 1000 + 1) * 100);

function body(cents) {
  const b = { amount: cents, currency: 'BRL' };
  if (CALLBACK_URL) b.callback_url = CALLBACK_URL;
  return JSON.stringify(b);
}

function post(key, cents, type) {
  return http.post(`${API_URL}/payments`, body(cents), { headers: headers(key), tags: { name: 'create', type } });
}

const get = (id, type) => http.get(`${API_URL}/payments/${id}`, { headers: { Authorization: `Bearer ${API_KEY}` }, tags: { name: 'get', type } });

export function create() {
  const res = post(`${RUN_ID}-${__VU}-${__ITER}`, amount(), 'load');
  check(res, { 'created (201)': (r) => r.status === 201 });
}

const known = []; // ids this VU created, for the reads of the mixed scenario

export function mixed() {
  if (known.length === 0 || Math.random() < 0.7) {
    const res = post(`${RUN_ID}-${__VU}-${__ITER}`, amount(), 'load');
    if (check(res, { 'created (201)': (r) => r.status === 201 })) {
      known.push(res.json('id'));
      if (known.length > 50) known.shift();
    }
    return;
  }
  const res = get(known[Math.floor(Math.random() * known.length)], 'load');
  check(res, { 'read (200)': (r) => r.status === 200 });
}

export function idempotent() {
  const i = Math.floor(Math.random() * IDEM_KEYS);
  // Same key, same body every time: only the first request creates.
  const res = post(`${RUN_ID}-idem-${i}`, (i + 1) * 100, 'load');
  check(res, { 'created or replayed': (r) => r.status === 200 || r.status === 201 });
  if (res.status === 200) replays.add(1);
}

const FINAL = ['APPROVED', 'DECLINED', 'FAILED'];

export function probe() {
  const start = Date.now();
  const res = post(`${RUN_ID}-probe-${__VU}-${__ITER}`, amount(), 'probe');
  if (!check(res, { 'probe created': (r) => r.status === 201 })) return;
  const id = res.json('id');
  while ((Date.now() - start) / 1000 < PROBE_TIMEOUT) {
    sleep(0.25);
    const p = get(id, 'probe');
    if (p.status === 200 && FINAL.includes(p.json('status'))) {
      e2eFinal.add(Date.now() - start);
      return;
    }
  }
  e2eTimeouts.add(1);
}
