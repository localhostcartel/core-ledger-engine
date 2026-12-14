import http from 'k6/http';
import { check } from 'k6';
import { Counter, Trend } from 'k6/metrics';

const BASE_URL = __ENV.BASE_URL || 'http://localhost:8080';
const CONCURRENCY = Number(__ENV.CONCURRENCY || 50);
const TOTAL_TRANSFERS = Number(__ENV.TOTAL_TRANSFERS || 600);

const txLatency = new Trend('ledger_post_tx_duration_ms');
const txSuccess = new Counter('ledger_post_tx_success');

export const options = {
  scenarios: {
    concurrent_transfers: {
      executor: 'shared-iterations',
      vus: CONCURRENCY,
      iterations: TOTAL_TRANSFERS,
      maxDuration: '2m',
    },
  },
  thresholds: {
    http_req_failed: ['rate==0'],
    checks: ['rate==1'],
    http_req_duration: ['p(95)<250'],
  },
};

function postJSON(path, payload, headers = {}) {
  return http.post(`${BASE_URL}${path}`, JSON.stringify(payload), {
    headers: Object.assign({ 'Content-Type': 'application/json' }, headers),
  });
}

export function setup() {
  const health = http.get(`${BASE_URL}/healthz`);
  if (health.status !== 200) {
    throw new Error(`server unhealthy: ${health.status}`);
  }

  const treasury = JSON.parse(
    postJSON('/v1/accounts', {
      name: 'k6-treasury-usd',
      account_type: 'ASSET',
      currency: 'USD',
    }).body
  );

  const wallets = [];
  const initialEach = 10000000;
  for (let i = 0; i < 6; i++) {
    const w = JSON.parse(
      postJSON('/v1/accounts', {
        name: `k6-wallet-${i}`,
        account_type: 'LIABILITY',
        currency: 'USD',
      }).body
    );
    wallets.push(w);

    const fundRes = postJSON('/v1/transactions', {
      idempotency_key: `k6-fund-${w.id}-${Date.now()}`,
      reference: 'K6-SEED',
      legs: [
        { account_id: treasury.id, currency: 'USD', direction: 'DEBIT', amount_minor: initialEach },
        { account_id: w.id, currency: 'USD', direction: 'CREDIT', amount_minor: initialEach },
      ],
    });
    if (fundRes.status !== 201) {
      throw new Error(`failed to fund wallet ${i}: ${fundRes.status} ${fundRes.body}`);
    }
  }

  return { treasury, wallets, initialEach };
}

export default function (data) {
  const n = data.wallets.length;
  const idx = __ITER;
  let from = data.wallets[idx % n];
  let to = data.wallets[(idx + 1) % n];
  if (idx % 2 === 1) {
    const tmp = from;
    from = to;
    to = tmp;
  }

  const amount = 100 + (idx % 500);
  const key = `k6-xfer-${idx}-${from.id.slice(0, 8)}`;

  const res = postJSON(
    '/v1/transactions',
    {
      reference: `K6-${idx}`,
      legs: [
        { account_id: from.id, currency: 'USD', direction: 'DEBIT', amount_minor: amount },
        { account_id: to.id, currency: 'USD', direction: 'CREDIT', amount_minor: amount },
      ],
    },
    { 'Idempotency-Key': key }
  );

  txLatency.add(res.timings.duration);
  const ok = check(res, {
    'status is 201': (r) => r.status === 201,
  });
  if (ok) {
    txSuccess.add(1);
  }
}

export function teardown(data) {
  let sum = 0;
  for (const w of data.wallets) {
    const balRes = http.get(`${BASE_URL}/v1/accounts/${w.id}`);
    const body = JSON.parse(balRes.body);
    if (body.balance_drift_minor !== 0) {
      throw new Error(`Balance drift detected on ${w.id}: ${body.balance_drift_minor}`);
    }
    sum += body.derived_balance_minor;
  }

  const expected = data.wallets.length * data.initialEach;
  if (sum !== expected) {
    throw new Error(`Conservation check failed: sum=${sum}, expected=${expected}`);
  }

  const auditRes = http.get(`${BASE_URL}/v1/audit/verify`);
  const audit = JSON.parse(auditRes.body);
  if (auditRes.status !== 200 || !audit.valid) {
    throw new Error(`Audit chain verification failed: ${auditRes.body}`);
  }
}
