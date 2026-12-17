import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';

// 一条“只读业务链”= 用户查看自己已完成任务的多服务查询链路：
// 列表 -> 详情 -> 骑手 -> 支付 -> 通知未读。
// 每个 VU 循环执行这条链路，五步均成功才记一次 business_chain_success。
const businessTx = new Counter('business_chain_success');
const businessTxDuration = new Trend('business_chain_success_duration');

export const options = {
  scenarios: {
    business: {
      executor: 'constant-vus',
      vus: Number(__ENV.VUS || 75),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '5s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate<0.01'],
  },
};

const BASE_URL = (__ENV.BASE_URL || 'http://127.0.0.1:18088').replace(/\/$/, '');
const EMAIL = __ENV.EMAIL || 'user@cityflow.local';
const PASSWORD = __ENV.PASSWORD || 'cityflow123';
const INCLUDE_UNREAD = (__ENV.INCLUDE_UNREAD || 'true').toLowerCase() !== 'false';

function jsonHeaders(token) {
  return {
    headers: {
      Authorization: `Bearer ${token}`,
      'Content-Type': 'application/json',
    },
  };
}

export function setup() {
  const providedToken = __ENV.TOKEN || '';
  let token = providedToken;
  if (!token) {
    const login = http.post(
      `${BASE_URL}/api/v1/auth/login`,
      JSON.stringify({ email: EMAIL, password: PASSWORD }),
      { headers: { 'Content-Type': 'application/json' }, tags: { step: 'login' } },
    );
    if (login.status !== 200) {
      throw new Error(`login failed: HTTP ${login.status}`);
    }
    token = login.json('access_token');
  }

  let taskId = __ENV.TASK_ID || '';
  if (!taskId) {
    const list = http.get(
      `${BASE_URL}/api/v1/tasks?status=COMPLETED&limit=20`,
      { headers: { Authorization: `Bearer ${token}` }, tags: { step: 'setup_list' } },
    );
    if (list.status !== 200) {
      throw new Error(`list tasks failed: HTTP ${list.status}`);
    }
    const items = list.json('data') || [];
    const withRider = items.find((item) => item.worker_id) || items[0];
    if (!withRider || !withRider.id) {
      throw new Error('no completed task found; create/complete one task before the business flow test');
    }
    taskId = withRider.id;
  }

  // 脚本传入 TOKEN 时不把 token 放进 setup_data，避免 k6 summary 落盘带敏感信息。
  return providedToken ? { taskId } : { token, taskId };
}

export default function (data) {
  const token = __ENV.TOKEN || data.token;
  const started = Date.now();
  let ok = true;

  const list = http.get(
    `${BASE_URL}/api/v1/tasks?status=COMPLETED&limit=1`,
    { headers: { Authorization: `Bearer ${token}` }, tags: { step: 'list' } },
  );
  ok = check(list, { 'list 200': (r) => r.status === 200 }) && ok;

  const detail = http.get(
    `${BASE_URL}/api/v1/tasks/${data.taskId}`,
    { headers: { Authorization: `Bearer ${token}` }, tags: { step: 'detail' } },
  );
  ok = check(detail, { 'detail 200': (r) => r.status === 200 }) && ok;

  const rider = http.get(
    `${BASE_URL}/api/v1/tasks/${data.taskId}/rider`,
    { headers: { Authorization: `Bearer ${token}` }, tags: { step: 'rider' } },
  );
  ok = check(rider, { 'rider 200': (r) => r.status === 200 }) && ok;

  const payment = http.get(
    `${BASE_URL}/api/v1/tasks/${data.taskId}/payment`,
    { headers: { Authorization: `Bearer ${token}` }, tags: { step: 'payment' } },
  );
  ok = check(payment, { 'payment 200': (r) => r.status === 200 }) && ok;

  const unread = INCLUDE_UNREAD
    ? http.get(
      `${BASE_URL}/api/v1/notifications/unread`,
      { headers: { Authorization: `Bearer ${token}` }, tags: { step: 'unread' } },
    )
    : null;
  if (unread) {
    ok = check(unread, { 'unread 200': (r) => r.status === 200 }) && ok;
  }

  if (ok) {
    businessTx.add(1);
    businessTxDuration.add(Date.now() - started);
  }
}
