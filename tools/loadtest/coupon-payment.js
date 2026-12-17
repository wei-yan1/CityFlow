// 带券支付写链路：
//  coupon_pay     —— 领券 -> 创建报价任务(1000分) -> 带券创建支付单(验证实付900/折扣100)
//                    -> mock 支付 -> 验证券变 USED。全部成功记 1 个 coupon_pay_tx。
//  coupon_release —— 同上支付成功后取消任务 -> 退款 -> 验证券被释放回 UNUSED。
//                    这条覆盖退款释放优惠券的竞态加固路径（completeRefund -> release）。
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { BASE, STAMP, envJSON, params, createTask } from './write-lib.js';

const payTx = new Counter('coupon_pay_tx');
const payTxDuration = new Trend('coupon_pay_tx_duration');
const discountOk = new Counter('coupon_discount_ok');
const releaseTx = new Counter('coupon_release_tx');

const PAY_COUPON = __ENV.LT_PAY_COUPON_ID || '';
const USER_TOKENS = envJSON('USER_TOKENS', []);

export const options = {
  scenarios: {
    coupon_pay: {
      executor: 'constant-vus',
      vus: Number(__ENV.CP_VUS || 30),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '15s',
      exec: 'payLoop',
      startTime: '0s',
    },
    coupon_release: {
      executor: 'constant-vus',
      vus: Number(__ENV.RELEASE_VUS || 4),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '20s',
      exec: 'releaseLoop',
      startTime: `${Number(__ENV.DURATION_SECONDS || 30) + 2}s`,
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate<0.001'],
    checks: ['rate>0.99'],
  },
};

function claimCoupon(token, step) {
  const res = http.post(`${BASE}/api/v1/coupons/${PAY_COUPON}/claim`, null, params(token, step));
  if (!check(res, { 'claim 200': (r) => r.status === 200 })) return null;
  return res.json('coupon.id');
}

function couponStatus(token, claimId, status) {
  const res = http.get(`${BASE}/api/v1/coupons/mine?status=${status}&limit=100`, params(token, 'coupon_mine'));
  if (res.status !== 200) return false;
  const items = res.json('coupons') || [];
  return items.some((c) => c.id === claimId);
}

export function payLoop() {
  if (!PAY_COUPON || USER_TOKENS.length === 0) throw new Error('LT_PAY_COUPON_ID / user tokens missing');
  const token = USER_TOKENS[(__VU - 1) % USER_TOKENS.length];
  const started = Date.now();

  const claimId = claimCoupon(token, 'cp_claim');
  if (!claimId) return;

  const created = createTask(token, `cp-${STAMP}`, `lt-cp-${STAMP}-${__VU}-${__ITER}`, 1000);
  if (!check(created, { 'task created 201': (r) => r.status === 201 })) return;
  const taskId = created.json('id');

  const charge = http.post(`${BASE}/api/v1/tasks/${taskId}/payment`,
    JSON.stringify({ provider: 'MOCK', user_coupon_id: claimId, idempotency_key: `lt-cp-${STAMP}-${__VU}-${__ITER}` }),
    params(token, 'cp_charge'));
  const chargeOk = check(charge, {
    'charge created': (r) => r.status === 201 || r.status === 200,
    'discount 100': (r) => r.json('payment.discount_fen') === 100,
    'payable 900': (r) => r.json('payment.amount_fen') === 900,
    'coupon locked': (r) => r.json('payment.coupon_claim_id') === claimId,
  });
  if (!chargeOk) return;
  discountOk.add(1);
  const paymentId = charge.json('payment.id');

  const paid = http.post(`${BASE}/api/v1/payments/${paymentId}/mock-pay`, null, params(token, 'cp_mock_pay'));
  if (!check(paid, { 'mock pay 200': (r) => r.status === 200, 'order PAID': (r) => r.json('payment.status') === 'PAID' })) return;

  if (!check(null, { 'coupon USED': () => couponStatus(token, claimId, 'USED') })) return;

  payTx.add(1);
  payTxDuration.add(Date.now() - started);
}

export function releaseLoop() {
  if (!PAY_COUPON || USER_TOKENS.length === 0) throw new Error('LT_PAY_COUPON_ID / user tokens missing');
  const payVUs = Number(__ENV.CP_VUS || 30);
  const token = USER_TOKENS[(payVUs + __VU - 1) % USER_TOKENS.length];

  const claimId = claimCoupon(token, 'rel_claim');
  if (!claimId) return;
  const created = createTask(token, `rel-${STAMP}`, `lt-rel-${STAMP}-${__VU}-${__ITER}`, 1000);
  if (!check(created, { 'task created 201': (r) => r.status === 201 })) return;
  const taskId = created.json('id');
  const charge = http.post(`${BASE}/api/v1/tasks/${taskId}/payment`,
    JSON.stringify({ provider: 'MOCK', user_coupon_id: claimId, idempotency_key: `lt-rel-${STAMP}-${__VU}-${__ITER}` }),
    params(token, 'rel_charge'));
  if (!check(charge, { 'charge created': (r) => r.status === 201 || r.status === 200 })) return;
  const paymentId = charge.json('payment.id');
  const paid = http.post(`${BASE}/api/v1/payments/${paymentId}/mock-pay`, null, params(token, 'rel_mock_pay'));
  if (!check(paid, { 'mock pay 200': (r) => r.status === 200 })) return;

  // 取消已支付任务 -> 退款（mock 渠道即时）-> completeRefund 释放优惠券。
  const cancel = http.del(`${BASE}/api/v1/tasks/${taskId}`, null, params(token, 'rel_cancel'));
  if (!check(cancel, { 'cancel 200': (r) => r.status === 200 })) return;

  let refunded = false;
  for (let i = 0; i < 60; i++) {
    sleep(0.25);
    const order = http.get(`${BASE}/api/v1/tasks/${taskId}/payment`, params(token, 'rel_poll'));
    if (order.status === 200 && order.json('payment.status') === 'REFUNDED') { refunded = true; break; }
  }
  if (!check(null, { 'order REFUNDED': () => refunded })) return;
  if (!check(null, { 'coupon released UNUSED': () => couponStatus(token, claimId, 'UNUSED') })) return;
  releaseTx.add(1);
}
