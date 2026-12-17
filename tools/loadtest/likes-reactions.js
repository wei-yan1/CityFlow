// 点赞/表态写链路 TPS：
//  - 商家点赞 POST /merchants/:id/likes（Discovery：MySQL 月度事实表 + Redis 投影）
//  - 通用表态 POST /reactions（Reaction 服务：Redis 请求路径事实源 + MQ 绝对值投影）
// 每轮两个写各记一次 tx；active 交替 true/false，保证每次都是真实状态翻转写。
import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';
import { BASE, envJSON, params } from './write-lib.js';

const merchantLikeTx = new Counter('merchant_like_tx');
const reactionTx = new Counter('reaction_tx');
const merchantLikeDuration = new Trend('merchant_like_duration');
const reactionDuration = new Trend('reaction_duration');

export const options = {
  scenarios: {
    likes_reactions: {
      executor: 'constant-vus',
      vus: Number(__ENV.LIKE_VUS || 20),
      duration: __ENV.DURATION || '30s',
      gracefulStop: '5s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'max', 'p(90)', 'p(95)', 'p(99)'],
  thresholds: {
    http_req_failed: ['rate<0.001'],
    checks: ['rate>0.999'],
  },
};

const USER_TOKENS = envJSON('USER_TOKENS', []);
const MERCHANT_IDS = envJSON('MERCHANT_IDS', []);
const TARGET_POOL = Number(__ENV.REACTION_TARGETS || 64);

export default function () {
  if (USER_TOKENS.length === 0) throw new Error('USER_TOKENS is empty; run via run-write.ps1');
  const token = USER_TOKENS[(__VU - 1) % USER_TOKENS.length];
  const active = __ITER % 2 === 0;

  if (MERCHANT_IDS.length > 0) {
    const merchantId = MERCHANT_IDS[(__VU + __ITER) % MERCHANT_IDS.length];
    const t0 = Date.now();
    const like = http.post(
      `${BASE}/api/v1/merchants/${merchantId}/likes`,
      JSON.stringify({ active }),
      params(token, 'merchant_like'));
    if (check(like, { 'merchant like 200': (r) => r.status === 200 })) {
      merchantLikeTx.add(1);
      merchantLikeDuration.add(Date.now() - t0);
    }
  }

  // 合成目标 ID（lt- 前缀）：Reaction 不校验目标存在性，投影对不存在的行是 no-op，
  // 不污染演示数据的真实点赞数。
  const targetId = `lt-pr-${(__VU * 7 + __ITER) % TARGET_POOL}`;
  const t1 = Date.now();
  const reaction = http.post(
    `${BASE}/api/v1/reactions`,
    JSON.stringify({ target_type: 'PLACE_REVIEW', target_id: targetId, kind: 'LIKE', active }),
    params(token, 'reaction'));
  if (check(reaction, { 'reaction 200': (r) => r.status === 200 })) {
    reactionTx.add(1);
    reactionDuration.add(Date.now() - t1);
  }
}