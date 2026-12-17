import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';
import exec from 'k6/execution';
import { BASE, envJSON, params } from './write-lib.js';

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 399 }, 409));

const MODE = __ENV.RACE_MODE || 'task';
const ATTEMPTS = Number(__ENV.RACE_ATTEMPTS || 200);
const VUS = Number(__ENV.RACE_VUS || 20);
const RACE_TASK_IDS = envJSON('RACE_TASK_IDS', []);
const USER_TOKENS = envJSON('USER_TOKENS', []);
const RIDER_TOKENS = envJSON('RIDER_TOKENS', []);
const wins = new Counter('race_wins');
const conflicts = new Counter('race_conflicts');
const unexpected = new Counter('race_unexpected');
const attempts = new Counter('race_attempts');

export const options = {
  scenarios: {
    correctness_race: {
      executor: 'shared-iterations',
      vus: VUS,
      iterations: ATTEMPTS,
      maxDuration: '90s',
    },
  },
  thresholds: { checks: ['rate==1'], http_req_failed: ['rate==0'] },
};

export default function () {
  const index = Number(exec.scenario.iterationInTest);
  let response;
  if (MODE === 'coupon') {
    if (index >= USER_TOKENS.length) throw new Error(`need ${ATTEMPTS} unique USER tokens, have ${USER_TOKENS.length}`);
    if (!__ENV.LT_RACE_COUPON_ID) throw new Error('LT_RACE_COUPON_ID is empty');
    response = http.post(`${BASE}/api/v1/coupons/${__ENV.LT_RACE_COUPON_ID}/claim`, null,
      params(USER_TOKENS[index], 'coupon_race'));
  } else {
    if (RACE_TASK_IDS.length === 0 || RIDER_TOKENS.length === 0) throw new Error('task race fixtures are empty');
    const taskId = RACE_TASK_IDS[index % RACE_TASK_IDS.length];
    const riderToken = RIDER_TOKENS[(index + 1) % RIDER_TOKENS.length];
    response = http.post(`${BASE}/api/v1/tasks/${taskId}/claim`, null, params(riderToken, 'task_race'));
  }

  attempts.add(1);
  if (!check(response, { 'race outcome is 200 or expected 409': (r) => r.status === 200 || r.status === 409 })) {
    unexpected.add(1);
    return;
  }
  if (response.status === 200) wins.add(1);
  else conflicts.add(1);
}
