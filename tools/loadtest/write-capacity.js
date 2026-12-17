import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import exec from 'k6/execution';
import { BASE, STAMP, envJSON, params, createTask, payTask, setStatus } from './write-lib.js';

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 399 }, 429));

const PHASE = __ENV.PHASE || 'preflight';
const FLOW = __ENV.FLOW || 'payment';
const RATE = Number(__ENV.RATE || 1);
const DURATION = __ENV.DURATION || '10s';
const ITERATIONS = Number(__ENV.ITERATIONS || 1);
const TIME_UNIT = __ENV.TIME_UNIT || '1s';
const PREALLOCATED_VUS = Number(__ENV.PREALLOCATED_VUS || Math.max(4, RATE * 2));
const MAX_VUS = Number(__ENV.MAX_VUS || Math.max(PREALLOCATED_VUS, RATE * 8));
const MAX_CLAIM_ATTEMPTS = 5;
const CLAIM_BACKOFF_MS = [50, 100, 200, 400];

const started = new Counter('txn_started');
const succeeded = new Counter('txn_success');
const failed = new Counter('txn_failed');
const txnDuration = new Trend('txn_duration');
const claimPending = new Counter('coupon_claim_pending');
const claimRetries = new Counter('coupon_claim_retries');
const claimPendingExhausted = new Counter('coupon_claim_pending_exhausted');

const USER_TOKENS = envJSON('USER_TOKENS', []);
const RIDER_TOKENS = envJSON('RIDER_TOKENS', []);
const MERCHANT_IDS = envJSON('MERCHANT_IDS', []);
const PAY_COUPON = __ENV.LT_PAY_COUPON_ID || '';
const ROUND = __ENV.ROUND || 'preflight';

export const options = {
  scenarios: {
    write_flow: PHASE === 'arrival'
      ? {
        executor: 'constant-arrival-rate',
        startTime: __ENV.START_TIME || '0s',
        rate: RATE,
        timeUnit: TIME_UNIT,
        duration: DURATION,
        preAllocatedVUs: PREALLOCATED_VUS,
        maxVUs: MAX_VUS,
        gracefulStop: '20s',
      }
      : {
        executor: 'shared-iterations',
        vus: 1,
        iterations: ITERATIONS,
        maxDuration: '90s',
      },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    checks: ['rate==1'],
    http_req_failed: ['rate<0.001'],
  },
};

function boundedOptions(token, step, extraHeaders) {
  return { ...params(token, step, extraHeaders), timeout: __ENV.REQUEST_TIMEOUT || '10s' };
}

function tokenAt(pool, index, label) {
  if (pool.length === 0) throw new Error(`${label} token pool is empty`);
  if (index < 0 || index >= pool.length) {
    throw new Error(`${label} token pool exhausted at iteration ${index}; provision at least ${index + 1} accounts`);
  }
  return pool[index];
}

function checkResponse(response, label, predicate) {
  return check(response, { [label]: predicate });
}

function claimCoupon(token, key, step) {
  if (!PAY_COUPON) throw new Error('LT_PAY_COUPON_ID is empty');
  for (let attempt = 0; attempt < MAX_CLAIM_ATTEMPTS; attempt++) {
    const response = http.post(`${BASE}/api/v1/coupons/${PAY_COUPON}/claim`, null,
      boundedOptions(token, step, { 'Idempotency-Key': key }));
    if (response.status === 202) {
      claimPending.add(1);
      if (attempt + 1 === MAX_CLAIM_ATTEMPTS) {
        claimPendingExhausted.add(1);
        check(null, { [`${step} completed before bounded pending deadline`]: () => false });
        return null;
      }
      claimRetries.add(1);
      sleep(CLAIM_BACKOFF_MS[attempt] / 1000);
      continue;
    }
    if (!checkResponse(response, `${step} returns 200`, (r) => r.status === 200)) return null;
    let id = '';
    let status = '';
    try {
      id = response.json('coupon.id') || '';
      status = response.json('coupon.status') || '';
    } catch (_) { }
    if (!check(null, {
      [`${step} returns claim id and UNUSED state`]: () => Boolean(id) && status === 'UNUSED',
    })) return null;
    return id;
  }
  return null;
}

function couponStatus(token, claimId, expectedStatus, step) {
  let found = false;
  for (let attempt = 0; attempt < 20; attempt++) {
    const response = http.get(`${BASE}/api/v1/coupons/mine?status=${expectedStatus}&limit=100`,
      boundedOptions(token, step));
    if (!checkResponse(response, `${step} returns 200`, (r) => r.status === 200)) return false;
    let items = [];
    try { items = response.json('coupons') || []; } catch (_) { }
    if (items.some((item) => item.id === claimId)) { found = true; break; }
    if (attempt < 19) sleep(0.25);
  }
  return check(null, { [`${step} contains expected claim within 5s`]: () => found });
}

function makeTask(token, suffix, amountFen) {
  const key = `lt-${FLOW}-${STAMP}-${ROUND}-${exec.scenario.iterationInTest}`;
  const response = createTask(token, `${FLOW}-${STAMP}-${ROUND}`, key, amountFen);
  if (!checkResponse(response, 'task created', (r) => r.status === 201)) return null;
  return { id: response.json('id'), key };
}

function paymentFlow(index, lifecycle) {
  const userToken = tokenAt(USER_TOKENS, index, 'user');
  const task = makeTask(userToken, index, 100);
  if (!task) return false;
  const { charge, paid, paymentId } = payTask(userToken, task.id);
  if (!checkResponse(charge, 'payment charge created', (r) => r.status === 201 || r.status === 200)) return false;
  if (!checkResponse(paid, 'payment reached PAID', (r) => r.status === 200 && r.json('payment.status') === 'PAID')) return false;
  if (!paymentId) return check(null, { 'payment id returned': () => false });
  if (!lifecycle) return true;

  const riderToken = tokenAt(RIDER_TOKENS, index, 'rider');
  const claimed = http.post(`${BASE}/api/v1/tasks/${task.id}/claim`, null, boundedOptions(riderToken, 'lifecycle_claim'));
  if (!checkResponse(claimed, 'task claimed', (r) => r.status === 200 && r.json('status') === 'CLAIMED')) return false;
  for (const next of ['ARRIVED', 'PROCESSING', 'COMPLETED']) {
    const response = setStatus(riderToken, task.id, next);
    if (!checkResponse(response, `task reached ${next}`, (r) => r.status === 200 && r.json('status') === next)) return false;
  }
  return true;
}

function couponFlow(index) {
  const token = tokenAt(USER_TOKENS, index, 'coupon user');
  const key = `lt-coupon-${STAMP}-${ROUND}-${index}`;
  const claimId = claimCoupon(token, key, 'coupon_claim');
  if (!claimId) return false;
  const replayId = claimCoupon(token, key, 'coupon_claim_replay');
  return check(null, { 'idempotent replay returns same claim': () => replayId === claimId });
}

function couponPaymentFlow(index, refund) {
  const token = tokenAt(USER_TOKENS, index, 'coupon payment user');
  const claimId = claimCoupon(token, `lt-couponpay-${STAMP}-${ROUND}-${index}`, 'couponpay_claim');
  if (!claimId) return false;
  const task = makeTask(token, index, 1000);
  if (!task) return false;

  const charge = http.post(`${BASE}/api/v1/tasks/${task.id}/payment`, JSON.stringify({
    provider: 'MOCK',
    user_coupon_id: claimId,
    idempotency_key: `lt-couponpay-${STAMP}-${ROUND}-${index}`,
  }), boundedOptions(token, 'couponpay_charge'));
  if (!checkResponse(charge, 'coupon payment charge created', (r) => r.status === 201 || r.status === 200)) return false;
  const validQuote = checkResponse(charge, 'coupon discount and payable amount correct', (r) =>
    r.json('payment.discount_fen') === 100 && r.json('payment.amount_fen') === 900 &&
    r.json('payment.coupon_claim_id') === claimId);
  if (!validQuote) return false;
  const paymentId = charge.json('payment.id');
  const paid = http.post(`${BASE}/api/v1/payments/${paymentId}/mock-pay`, null, boundedOptions(token, 'couponpay_mock_pay'));
  if (!checkResponse(paid, 'coupon payment reached PAID', (r) => r.status === 200 && r.json('payment.status') === 'PAID')) return false;

  if (!refund) return couponStatus(token, claimId, 'USED', 'couponpay_used');
  if (!couponStatus(token, claimId, 'USED', 'coupon_release_used')) return false;

  const cancelled = http.del(`${BASE}/api/v1/tasks/${task.id}`, null, boundedOptions(token, 'coupon_release_cancel'));
  if (!checkResponse(cancelled, 'paid task cancellation accepted', (r) => r.status === 200)) return false;
  let refunded = false;
  for (let attempt = 0; attempt < 20; attempt++) {
    const order = http.get(`${BASE}/api/v1/tasks/${task.id}/payment`, boundedOptions(token, 'coupon_release_poll'));
    if (order.status === 200 && order.json('payment.status') === 'REFUNDED') { refunded = true; break; }
    if (order.status !== 200) break;
    sleep(0.25);
  }
  if (!check(null, { 'refund reached REFUNDED within bounded poll': () => refunded })) return false;
  return couponStatus(token, claimId, 'UNUSED', 'coupon_release_unused');
}

function likesFlow(index) {
  const token = tokenAt(USER_TOKENS, index, 'reaction user');
  const active = ((index + Number(__ENV.ROUND_INDEX || 0)) % 2) === 0;
  if (MERCHANT_IDS.length > 0) {
    const merchantId = MERCHANT_IDS[index % MERCHANT_IDS.length];
    const like = http.post(`${BASE}/api/v1/merchants/${merchantId}/likes`, JSON.stringify({ active }),
      boundedOptions(token, 'merchant_like'));
    if (!checkResponse(like, 'merchant like accepted', (r) => r.status === 200)) return false;
  }
  const reaction = http.post(`${BASE}/api/v1/reactions`, JSON.stringify({
    target_type: 'PLACE_REVIEW', target_id: `lt-capacity-${STAMP}-${ROUND}-${index}`, kind: 'LIKE', active: true,
  }), boundedOptions(token, 'reaction'));
  return checkResponse(reaction, 'reaction accepted', (r) => r.status === 200);
}

function locationFlow(index) {
  const token = tokenAt(RIDER_TOKENS, index, 'location rider');
  const latitude = 25.281 + ((index % 10) * 0.001);
  const longitude = 110.292 + ((index % 10) * 0.001);
  const observedAt = Date.now();
  const body = JSON.stringify({
    latitude, longitude, accuracy: 5, observed_at: new Date(observedAt).toISOString(), source: 'simulated',
  });
  const report = http.post(`${BASE}/api/v1/riders/me/location`, body, boundedOptions(token, 'location_report'));
  if (!checkResponse(report, 'first location report accepted', (r) => r.status === 200)) return false;
  if (PHASE !== 'preflight') return true;
  const replay = http.post(`${BASE}/api/v1/riders/me/location`, JSON.stringify({
    latitude, longitude, accuracy: 5, observed_at: new Date(observedAt + 1).toISOString(), source: 'simulated',
  }), boundedOptions(token, 'location_replay'));
  return checkResponse(replay, 'immediate location replay throttled', (r) => r.status === 429);
}

function runFlow() {
  const index = Number(exec.scenario.iterationInTest);
  switch (FLOW) {
    case 'payment': return paymentFlow(index, false);
    case 'lifecycle': return paymentFlow(index, true);
    case 'coupon': return couponFlow(index);
    case 'couponpay': return couponPaymentFlow(index, false);
    case 'coupon_release': return couponPaymentFlow(index, true);
    case 'likes': return likesFlow(index);
    case 'location': return locationFlow(index);
    default: throw new Error(`unsupported FLOW=${FLOW}`);
  }
}

export default function () {
  const startedAt = Date.now();
  started.add(1);
  let ok = false;
  try { ok = runFlow(); } catch (error) { console.error(`transaction failed (${FLOW}): ${error.message}`); }
  if (ok) succeeded.add(1);
  else failed.add(1);
  txnDuration.add(Date.now() - startedAt);
}
