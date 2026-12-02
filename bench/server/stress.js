// Stress yocache on :16768 with bitbake-shaped traffic. Every request is
// tagged machine=k6 / buildname=k6-stress (identity path prefix for reads,
// X-BitBake-var-* headers for uploads) so it can be told apart in the logs.
import http from 'k6/http';
import { check } from 'k6';
import crypto from 'k6/crypto';
import { SharedArray } from 'k6/data';

const BASE = __ENV.BASE || 'http://localhost:16768';
const ID = '/machine/k6/buildname/k6-stress';

const blobs = new SharedArray('blobs', () => JSON.parse(open('./blobs.json')));
const small = new SharedArray('small', () => JSON.parse(open('./blobs.json')).filter(b => b.size < 262144));

const hex = n => crypto.hexEncode(crypto.randomBytes(n));
const pick = a => a[Math.floor(Math.random() * a.length)];

export const options = {
  discardResponseBodies: true,
  scenarios: {
    reads: {
      executor: 'ramping-arrival-rate',
      exec: 'reads',
      startRate: 100, timeUnit: '1s',
      preAllocatedVUs: 200, maxVUs: 1000,
      stages: [
        { target: 100, duration: '2m' },   // warm baseline
        { target: 1000, duration: '3m' },  // ramp
        { target: 1000, duration: '2m' },  // hold
        { target: 3000, duration: '30s' }, // spike
        { target: 3000, duration: '1m' },
        { target: 200, duration: '1m' },   // recover
        { target: 200, duration: '1m' },
      ],
    },
    uploads: {
      // Off unless UPLOADS=1 (stress.sh STRESS_UPLOADS=1): see stress.sh.
      executor: 'constant-arrival-rate',
      exec: 'uploads',
      startTime: '3m',
      rate: 1, timeUnit: '1s', duration: '5m',
      preAllocatedVUs: 10, maxVUs: 20,
    },
  },
  thresholds: {
    'http_req_failed{scenario:reads}': ['rate<0.01'],
  },
};

if (__ENV.UPLOADS !== '1') delete options.scenarios.uploads;

// 70% HEAD of a stored blob, 20% GET of a small stored blob, 10% HEAD miss.
export function reads() {
  const r = Math.random();
  if (r < 0.7) {
    const b = pick(blobs);
    check(http.head(`${BASE}${ID}/${b.kind}/${b.path}`), { 'hit 200': res => res.status === 200 });
  } else if (r < 0.9) {
    const b = pick(small);
    check(http.get(`${BASE}${ID}/${b.kind}/${b.path}`), { 'get 200': res => res.status === 200 });
  } else {
    const h = hex(32);
    const p = `sstate/${h.slice(0, 2)}/${h.slice(2, 4)}/sstate:k6-miss:x86_64-linux:1.0:r0:x86_64:14:${h}_populate_sysroot.tar.zst`;
    // A miss is a 404 by design; tell k6 it's the expected answer.
    check(http.head(`${BASE}${ID}/${p}`, { responseCallback: http.expectedStatuses(404) }),
      { 'miss 404': res => res.status === 404 });
  }
}

const BODY = crypto.randomBytes(4 * 1024 * 1024);

export function uploads() {
  const h = hex(32);
  const p = `sstate/${h.slice(0, 2)}/${h.slice(2, 4)}/sstate:k6-stress:x86_64-linux:1.0:r0:x86_64:14:${h}_populate_sysroot.tar.zst`;
  const res = http.put(`${BASE}/${p}`, BODY, {
    headers: {
      'If-None-Match': '*',
      'X-BitBake-var-MACHINE': 'k6',
      'X-BitBake-var-BUILDNAME': 'k6-stress',
    },
  });
  check(res, { 'put 201': r => r.status === 201 });
}

export function handleSummary(data) {
  return { [__ENV.SUMMARY || 'summary.json']: JSON.stringify(data), stdout: '' };
}
