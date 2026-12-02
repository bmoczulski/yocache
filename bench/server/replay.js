// Replay a build's setscene-check lookups (extract-check-urls.sh) as fast as
// VUS closed-model workers allow: each VU sends its next HEAD only after the
// previous answer, like bitbake's checkstatus thread pool. Every request
// carries the identity machine=$REPLAY_MACHINE/buildname=$REPLAY_BUILDNAME
// (default bench/bench-replay) so it never counts towards a real build.
import http from 'k6/http';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';

const BASE = __ENV.BASE || 'http://localhost:16768';
const ID = `/machine/${__ENV.REPLAY_MACHINE || 'bench'}/buildname/${__ENV.REPLAY_BUILDNAME || 'bench-replay'}`;
const reqs = new SharedArray('r', () => JSON.parse(open(__ENV.URLS || './check-urls.json')));
const VUS = parseInt(__ENV.VUS || '16');

export const options = {
  discardResponseBodies: true,
  scenarios: {
    replay: __ENV.DURATION
      ? { executor: 'constant-vus', vus: VUS, duration: __ENV.DURATION }   // sustained.sh
      : { executor: 'shared-iterations', vus: VUS, iterations: reqs.length, maxDuration: '10m' },
  },
  summaryTrendStats: ['avg', 'med', 'p(95)', 'p(99)', 'max'],
};

export default function () {
  const r = reqs[exec.scenario.iterationInTest % reqs.length];
  http.head(`${BASE}${ID}/${r.k}/${r.p}`, { responseCallback: http.expectedStatuses(200, 404) });
}

export function handleSummary(data) {
  return { [__ENV.SUMMARY || 'summary.json']: JSON.stringify(data) };
}
