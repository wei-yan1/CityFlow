// 支付写链路 TPS：创建报价任务 -> 创建支付单 -> mock 支付（PENDING->PAID 落盘）。
// 每轮 3 个写请求 + 1 次幂等重放校验，全部成功记 1 个 payment_tx。
import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { BASE, STAMP, envJSON, params, createTask, payTask } from './write-lib.js';

const paymentTx = new Counter('payment_tx');
const paymentTxDuration = new Trend('payment_tx_duration');
const replayOk = new Counter('payment_replay_ok');

export const options = {
  scenarios: {
    payment_write: {
      executor: 'constant-vus',
      vus: Number(__ENV.PAY_VUS || 20),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '10s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate<0.001'],
    checks: ['rate>0.999'],
  },
};

const USER_TOKENS = envJSON('USER_TOKENS', []);

export default function () {
  if (USER_TOKENS.length === 0) throw new Error('USER_TOKENS is empty; run via run-write.ps1');
  const token = USER_TOKENS[(__VU - 1) % USER_TOKENS.length];
  const started = Date.now();

  const created = createTask(token, `pay-${STAMP}`, `lt-pay-${STAMP}-${__VU}-${__ITER}`);
  const createdOk = check(created, { 'task created 201': (r) => r.status === 201 });
  if (!createdOk) return;
  const taskId = created.json('id');

  const { charge, paid, paymentId } = payTask(token, taskId);
  const chargeOk = check(charge, { 'charge created': (r) => r.status === 201 || r.status === 200 });
  const paidOk = paid && check(paid, {
    'mock pay 200': (r) => r.status === 200,
    'order PAID': (r) => r.json('payment.status') === 'PAID',
  });
  if (!chargeOk || !paidOk) return;

  // 幂等重放：同一任务再次创建支付单，必须复用同一张订单，不允许出现第二张。
  const replay = http.post(
    `${BASE}/api/v1/tasks/${taskId}/payment`, '{}', params(token, 'charge_replay'));
  const sameOrder = check(replay, {
    'replay reuses order': (r) => (r.status === 200 || r.status === 201) && r.json('payment.id') === paymentId,
  });
  if (sameOrder) replayOk.add(1);

  paymentTx.add(1);
  paymentTxDuration.add(Date.now() - started);
}