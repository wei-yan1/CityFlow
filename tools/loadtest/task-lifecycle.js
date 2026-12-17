// 任务生命周期写 TPS：创建 -> 支付 -> 抢单 -> ARRIVED -> PROCESSING -> COMPLETED。
// 每轮 8 个写请求；COMPLETED 与 outbox 事件同事务落盘，结算由 Payment 异步消费。
// 全部成功记 1 个 lifecycle_tx。VU 数不能超过骑手 max_concurrent_tasks（runner 会设为 20）。
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { STAMP, envJSON, params, createTask, payTask, setStatus } from './write-lib.js';
import http from 'k6/http';
import { BASE } from './write-lib.js';

const lifecycleTx = new Counter('lifecycle_tx');
const lifecycleTxDuration = new Trend('lifecycle_tx_duration');

export const options = {
  scenarios: {
    task_lifecycle: {
      executor: 'constant-vus',
      vus: Number(__ENV.LIFE_VUS || 10),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '15s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate<0.001'],
    checks: ['rate>0.999'],
  },
};

const USER_TOKENS = envJSON('USER_TOKENS', []);
const RIDER_TOKENS = envJSON('RIDER_TOKENS', []);

export default function () {
  if (USER_TOKENS.length === 0 || RIDER_TOKENS.length === 0) {
    throw new Error('USER_TOKENS / RIDER_TOKENS empty; run via run-write.ps1');
  }
  const userToken = USER_TOKENS[(__VU - 1) % USER_TOKENS.length];
  const riderToken = RIDER_TOKENS[(__VU - 1) % RIDER_TOKENS.length];
  const started = Date.now();

  const created = createTask(userToken, `life-${STAMP}`, `lt-life-${STAMP}-${__VU}-${__ITER}`);
  if (!check(created, { 'task created 201': (r) => r.status === 201 })) return;
  const taskId = created.json('id');

  const { charge, paid } = payTask(userToken, taskId);
  if (!check(charge, { 'charge created': (r) => r.status === 201 || r.status === 200 })) return;
  if (!paid || !check(paid, { 'mock pay 200': (r) => r.status === 200 })) return;

  const claim = http.post(`${BASE}/api/v1/tasks/${taskId}/claim`, null, params(riderToken, 'claim'));
  if (!check(claim, {
    'claim 200': (r) => r.status === 200,
    'status CLAIMED': (r) => r.status === 200 && r.json('status') === 'CLAIMED',
  })) return;

  for (const next of ['ARRIVED', 'PROCESSING', 'COMPLETED']) {
    const res = setStatus(riderToken, taskId, next);
    if (!check(res, { [`status ${next}`]: (r) => r.status === 200 && r.json('status') === next })) return;
  }

  lifecycleTx.add(1);
  lifecycleTxDuration.add(Date.now() - started);
}