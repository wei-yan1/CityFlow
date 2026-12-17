// 优惠券领取写链路：
//  coupon_claim —— 吞吐：大库存 LOADTEST 券，每次领取带幂等键，并重放同键验证不重复扣库存。
//  coupon_race  —— 正确性：限量券（库存 N，每人限领 1），并发抢领，成功数必须恰好等于 N。
// 409（领完/限领）是 race 的预期结果，不计入错误率。
import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import exec from 'k6/execution';
import { BASE, STAMP, envJSON, params } from './write-lib.js';

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 399 }, 409));

const claimTx = new Counter('coupon_claim_tx');
const claimReplayOk = new Counter('coupon_claim_replay_ok');
const claimDuration = new Trend('coupon_claim_duration');
const claimWins = new Counter('coupon_claim_wins');
const claimConflicts = new Counter('coupon_claim_conflicts');

const PAY_COUPON = __ENV.LT_PAY_COUPON_ID || '';
const RACE_COUPON = __ENV.LT_RACE_COUPON_ID || '';
const ATTEMPTS = Number(__ENV.RACE_COUPON_ATTEMPTS || 200);
const USER_TOKENS = envJSON('USER_TOKENS', []);
const RIDER_TOKENS = envJSON('RIDER_TOKENS', []);
const POOL = USER_TOKENS.concat(RIDER_TOKENS);

export const options = {
  scenarios: {
    coupon_claim: {
      executor: 'constant-vus',
      vus: Number(__ENV.CLAIM_VUS || 40),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '10s',
      exec: 'claimLoop',
    },
    coupon_race: {
      executor: 'shared-iterations',
      vus: Number(__ENV.RACE_VUS || 10),
      iterations: ATTEMPTS,
      maxDuration: '120s',
      startTime: __ENV.COUPON_RACE_START || __ENV.DURATION || '30s',
      exec: 'raceLoop',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate<0.001'],
    checks: ['rate>0.999'],
  },
};

export function claimLoop() {
  if (!PAY_COUPON || POOL.length === 0) throw new Error('LT_PAY_COUPON_ID / tokens missing');
  // 每个 VU 绑定独立账号：同一账号并发领同一张券会撞 claim_no 唯一键产生 409，
  // 那是压测自身制造的假冲突，不是服务端缺陷。
  const token = POOL[(__VU - 1) % POOL.length];
  const key = `lt-claim-${STAMP}-${__VU}-${__ITER}`;
  const t0 = Date.now();
  const res = http.post(`${BASE}/api/v1/coupons/${PAY_COUPON}/claim`, null,
    params(token, 'coupon_claim', { 'Idempotency-Key': key }));
  const ok = check(res, {
    'claim 200': (r) => r.status === 200,
    'claim UNUSED': (r) => r.status === 200 && r.json('coupon.status') === 'UNUSED',
  });
  if (!ok) return;
  const claimId = res.json('coupon.id');

  // 同幂等键重放：必须返回同一张 claim，库存不重复扣。
  const replay = http.post(`${BASE}/api/v1/coupons/${PAY_COUPON}/claim`, null,
    params(token, 'coupon_claim_replay', { 'Idempotency-Key': key }));
  const replayOk = check(replay, {
    'replay 200': (r) => r.status === 200,
    'replay same claim': (r) => r.status === 200 && r.json('coupon.id') === claimId,
  });
  if (!replayOk) return;
  claimReplayOk.add(1);
  claimTx.add(1);
  claimDuration.add(Date.now() - t0);
}

export function raceLoop() {
  if (!RACE_COUPON || POOL.length === 0) throw new Error('LT_RACE_COUPON_ID / tokens missing');
  const token = POOL[exec.scenario.iterationInTest % POOL.length];
  const res = http.post(`${BASE}/api/v1/coupons/${RACE_COUPON}/claim`, null, params(token, 'coupon_race'));
  if (!check(res, { 'race outcome 200/409': (r) => r.status === 200 || r.status === 409 })) return;
  if (res.status === 200) claimWins.add(1);
  else claimConflicts.add(1);
}
