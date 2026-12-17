// 抢单竞争正确性：RACE_TASKS 张已支付的 OPEN 任务，RACE_ATTEMPTS 次并发 claim。
// 期望：每张任务恰好被抢到一次（200），其余全部 409。claim_wins 总数必须等于任务数。
// 这是正确性测试，不是吞吐测试；409 是预期结果，不计入 http_req_failed。
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';
import exec from 'k6/execution';
import { BASE, envJSON, params } from './write-lib.js';

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 399 }, 409));

const claimWins = new Counter('claim_wins');
const claimConflicts = new Counter('claim_conflicts');

const RACE_TASK_IDS = envJSON('RACE_TASK_IDS', []);
const ATTEMPTS = Number(__ENV.RACE_ATTEMPTS || 200);

export const options = {
  scenarios: {
    claim_race: {
      executor: 'shared-iterations',
      vus: Number(__ENV.RACE_VUS || 10),
      iterations: ATTEMPTS,
      maxDuration: '120s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate==0'],
    checks: ['rate>0.99'],
  },
};

const RIDER_TOKENS = envJSON('RIDER_TOKENS', []);

export default function () {
  if (RACE_TASK_IDS.length === 0 || RIDER_TOKENS.length === 0) {
    throw new Error('RACE_TASK_IDS / RIDER_TOKENS empty; run via run-write.ps1');
  }
  const taskId = RACE_TASK_IDS[exec.scenario.iterationInTest % RACE_TASK_IDS.length];
  const riderToken = RIDER_TOKENS[__VU % RIDER_TOKENS.length];
  const res = http.post(`${BASE}/api/v1/tasks/${taskId}/claim`, null, params(riderToken, 'race_claim'));
  const ok = check(res, { 'claim outcome 200/409': (r) => r.status === 200 || r.status === 409 });
  if (!ok) return;
  if (res.status === 200) claimWins.add(1);
  else claimConflicts.add(1);
}