import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import exec from 'k6/execution';

const BASE = (__ENV.BASE_URL || 'http://127.0.0.1:18088').replace(/\/+$/, '');
const RATE = Number(__ENV.RATE || 100);
const DURATION = __ENV.DURATION || '9.999s';
const TOKEN = __ENV.TOKEN || '';
const STAMP = __ENV.STAMP || 'local';
const PREALLOCATED_VUS = Number(__ENV.PREALLOCATED_VUS || 64);
const MAX_VUS = Number(__ENV.MAX_VUS || 512);
const MAX_P99_MS = Number(__ENV.MAX_P99_MS || 1000);
const TX_TIMEOUT = __ENV.REQUEST_TIMEOUT || '15s';

const started = new Counter('payment_tx_started');
const succeeded = new Counter('payment_tx_success');
const failed = new Counter('payment_tx_failed');
const transactionDuration = new Trend('payment_tx_duration');

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 399 }));

export const options = {
  scenarios: {
    payment_arrival: {
      executor: 'constant-arrival-rate',
      startTime: '1s',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: PREALLOCATED_VUS,
      maxVUs: MAX_VUS,
      gracefulStop: '20s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    checks: ['rate==1'],
    http_req_failed: ['rate<0.001'],
    payment_tx_duration: [`p(99)<${MAX_P99_MS}`],
  },
};

function requestOptions(token, step, extraHeaders) {
  const headers = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  if (extraHeaders) Object.assign(headers, extraHeaders);
  return { headers, tags: { step }, timeout: TX_TIMEOUT };
}

function recordCheck(response, label, predicate) {
  return check(response, { [label]: predicate });
}

export default function () {
  const token = TOKEN;
  if (!token) throw new Error('TOKEN is empty');
  const index = exec.scenario.iterationInTest;
  const key = `lt-payment-arrival-${STAMP}-${index}`;
  const began = Date.now();
  started.add(1);
  let ok = false;

  try {
    const task = http.post(`${BASE}/api/v1/tasks`, JSON.stringify({
      title: `LOADTEST payment-arrival-${STAMP}`,
      description: 'single-flow payment arrival benchmark',
      type: 'DELIVERY', priority: 1,
      pickup: '桂林电子科技大学金鸡岭校区', destination: '桂林市中心广场',
      pickup_location: { latitude: 25.281, longitude: 110.292 },
      destination_location: { latitude: 25.274, longitude: 110.295 },
      quoted_amount_fen: 100,
      contact_name: '压测账号', contact_phone: '13800000000',
    }), requestOptions(token, 'create_task', { 'Idempotency-Key': key }));
    if (!recordCheck(task, 'task created', (r) => r.status === 201)) return;
    const taskId = task.json('id');
    if (!taskId) {
      check(null, { 'task id returned': () => false });
      return;
    }

    const charge = http.post(`${BASE}/api/v1/tasks/${taskId}/payment`, '{}', requestOptions(token, 'create_charge'));
    if (!recordCheck(charge, 'payment charge created', (r) => r.status === 201 || r.status === 200)) return;
    const paymentId = charge.json('payment.id');
    if (!paymentId) {
      check(null, { 'payment id returned': () => false });
      return;
    }

    const paid = http.post(`${BASE}/api/v1/payments/${paymentId}/mock-pay`, null, requestOptions(token, 'mock_pay'));
    if (!recordCheck(paid, 'payment reached PAID', (r) => r.status === 200 && r.json('payment.status') === 'PAID')) return;

    const replay = http.post(`${BASE}/api/v1/tasks/${taskId}/payment`, '{}', requestOptions(token, 'charge_replay'));
    if (!recordCheck(replay, 'idempotent replay reuses payment',
      (r) => (r.status === 200 || r.status === 201) && r.json('payment.id') === paymentId)) return;
    ok = true;
  } catch (error) {
    console.error(`payment iteration ${index} failed: ${error.message}`);
  } finally {
    transactionDuration.add(Date.now() - began);
    if (ok) succeeded.add(1);
    else failed.add(1);
  }
}
