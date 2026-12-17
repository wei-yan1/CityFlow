// 位置上报写链路：POST /riders/me/location（Tracking：Redis Lua 原子写 + 轨迹）。
// 服务端按骑手限频：同一骑手 10s 内只接受一次上报（429），observed_at 必须严格递增。
// 因此本场景的容量口径 = 骑手数 / 10s，加压方式是加骑手，不是加单骑手频率。
// 每轮：正常上报（期望 200，记 location_tx）+ 立即重放（期望 429，验证限频真实生效）。
import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { BASE, envJSON, params } from './write-lib.js';

http.setResponseCallback(http.expectedStatuses({ min: 200, max: 399 }, 429));

const locationTx = new Counter('location_tx');
const throttleOk = new Counter('location_throttle_ok');
const replayChecked = new Counter('location_replay_checked');
const locationDuration = new Trend('location_duration');

const RIDER_TOKENS = envJSON('RIDER_TOKENS', []);
const RIDERS = Number(__ENV.LOC_RIDERS || 30);
const REPLAY_SAMPLES = Math.min(Number(__ENV.LOC_REPLAY_SAMPLES || 1), RIDERS);
const WINDOW_SECONDS = Number(__ENV.DURATION_SECONDS || 10);

export const options = {
  scenarios: {
    location_report: {
      executor: 'per-vu-iterations',
      vus: RIDERS,
      iterations: 1,
      maxDuration: __ENV.LOCATION_MAX_DURATION || '13s',
      gracefulStop: '3s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate==0'],
    checks: ['rate>0.98'],
  },
};

export default function () {
  if (RIDER_TOKENS.length === 0) throw new Error('RIDER_TOKENS empty; run via run-write.ps1');
  sleep(((__VU - 1) / RIDERS) * WINDOW_SECONDS);
  const riderToken = RIDER_TOKENS[(__VU - 1) % RIDER_TOKENS.length];
  const lat = 25.281 + ((__VU % 10) * 0.001) + Math.random() * 0.0005;
  const lng = 110.292 + ((__VU % 10) * 0.001) + Math.random() * 0.0005;
  const now = Date.now();

  const body = JSON.stringify({
    latitude: lat, longitude: lng, accuracy: 5,
    observed_at: new Date(now).toISOString(), source: 'simulated',
  });
  const t0 = Date.now();
  const res = http.post(`${BASE}/api/v1/riders/me/location`, body, params(riderToken, 'location'));
  // 上一轮运行残留的 10s 窗口可能让首轮吃到 429，属预期，不算错误。
  const ok = check(res, { 'location 200/429': (r) => r.status === 200 || r.status === 429 });
  if (ok && res.status === 200) {
    locationTx.add(1);
    locationDuration.add(Date.now() - t0);

    if (__VU > REPLAY_SAMPLES) return;

    // Keep the correctness probe small so expected 429s do not open the shared RPC breaker.
    const replay = http.post(
      `${BASE}/api/v1/riders/me/location`,
      JSON.stringify({
        latitude: lat, longitude: lng, accuracy: 5,
        observed_at: new Date(now + 1).toISOString(), source: 'simulated',
      }),
      params(riderToken, 'location_replay'));
    replayChecked.add(1);
    if (check(replay, { 'rapid replay throttled 429': (r) => r.status === 429 })) {
      throttleOk.add(1);
    }
  }
}
