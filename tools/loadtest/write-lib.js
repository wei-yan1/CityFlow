// 写链路压测共享库。token 一律从 __ENV 读取，绝不进入 setup_data / summary。
import http from 'k6/http';

export const BASE = (__ENV.BASE_URL || 'http://127.0.0.1:18088').replace(/\/+$/, '');
export const STAMP = __ENV.STAMP || 'local';

let tokenBundle;

export function envJSON(name, fallback) {
  if (__ENV.TOKEN_BUNDLE_FILE) {
    try {
      if (!tokenBundle) tokenBundle = JSON.parse(open(__ENV.TOKEN_BUNDLE_FILE));
      if (Object.prototype.hasOwnProperty.call(tokenBundle, name)) return tokenBundle[name];
    } catch (e) {
      throw new Error(`cannot read token bundle: ${e.message}`);
    }
  }
  const raw = __ENV[name];
  if (!raw) return fallback;
  try { return JSON.parse(raw); } catch (e) { return fallback; }
}

export function params(token, step, extraHeaders) {
  const headers = {
    Authorization: `Bearer ${token}`,
    'Content-Type': 'application/json',
  };
  if (extraHeaders) Object.assign(headers, extraHeaders);
  return { headers, tags: { step } };
}

// 创建带报价的任务。显式 pickup/destination 坐标走 explicitLocations 路径，
// 不依赖 Discovery 的 trusted-place 解析，压测数据自包含。
export function createTask(token, titleTag, idemKey, amountFen) {
  const body = JSON.stringify({
    title: `LOADTEST ${titleTag}`,
    description: 'write-path benchmark task',
    type: 'DELIVERY',
    priority: 1,
    pickup: '桂林电子科技大学金鸡岭校区',
    destination: '桂林市中心广场',
    pickup_location: { latitude: 25.281, longitude: 110.292 },
    destination_location: { latitude: 25.274, longitude: 110.295 },
    quoted_amount_fen: amountFen || 100,
    contact_name: '压测账号',
    contact_phone: '13800000000',
  });
  const extra = idemKey ? { 'Idempotency-Key': idemKey } : null;
  return http.post(`${BASE}/api/v1/tasks`, body, params(token, 'create_task', extra));
}

// 创建支付单并 mock 支付。金额由服务端从任务报价读取，客户端不传金额。
export function payTask(token, taskId) {
  const charge = http.post(
    `${BASE}/api/v1/tasks/${taskId}/payment`, '{}', params(token, 'create_charge'));
  if (charge.status !== 201 && charge.status !== 200) {
    return { charge, paid: null, paymentId: '' };
  }
  let paymentId = '';
  try { paymentId = charge.json('payment.id') || ''; } catch (e) { /* keep '' */ }
  if (!paymentId) return { charge, paid: null, paymentId: '' };
  const paid = http.post(
    `${BASE}/api/v1/payments/${paymentId}/mock-pay`, null, params(token, 'mock_pay'));
  return { charge, paid, paymentId };
}

export function setStatus(riderToken, taskId, status) {
  return http.post(
    `${BASE}/api/v1/tasks/${taskId}/status`,
    JSON.stringify({ status }),
    params(riderToken, `status_${status.toLowerCase()}`));
}
