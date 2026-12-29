<script lang="ts">
  import type { Stats } from '../lib/api';
  import { humanBytes, humanCount } from '../lib/format';
  import EChart, { type EChartOption } from '../lib/EChart.svelte';

  const DOWNLOADS = '#4992ff', SSTATE = '#7cffb2', FREE = '#2b313d';
  // Above the middle: the limit arcs reach out past the ring, and the free
  // slice's label below them, toward the legend
  const CENTER = ['50%', '43%'];

  type Props = { stats: Stats };
  let { stats }: Props = $props();

  // Hash-equiv rows have no byte figure on the server (they're a SQLite table,
  // not on-disk blobs) — the pie shows the two blob categories, and the
  // hash-equiv panel below reports its row counts instead.
  //
  // With a quota the whole ring is the quota: downloads fill it clockwise from
  // the top, sstate the other way round, and what's between them is free.
  // Without one there is nothing to be free of: the two kinds meet at the
  // bottom too, but each still starts at the top, so the ring reads the same.
  const quota = $derived(stats.quota_bytes ?? 0);
  const free = $derived(Math.max(0, quota - stats.downloads_bytes - stats.sstate_bytes));
  const slice = (name: string, value: number, color: string) => ({
    name,
    value,
    itemStyle: { color },
    label: { show: value > 0 },
    // Long enough to clear the limit arcs and ticks round the ring
    labelLine: { show: value > 0, length: 22 },
  });

  // A kind's max-size limit: a thin arc outside the ring over the range that
  // kind may keep, and a tick beyond the ring where it ends (one across the
  // ring cut the slices up like one more slice). Limits that add up to more than
  // the quota overlap: that part is open to either kind.
  const limitMarks = (max: number | undefined, color: string, clockwise: boolean, radius: number) => {
    if (!quota || !max || max >= quota) return [];
    const none = { itemStyle: { opacity: 0 } };
    const tick = quota * 0.005;
    const mark = (radius: [string, string], data: object[]) => ({
      type: 'pie' as const,
      center: CENTER,
      radius,
      clockwise,
      silent: true,
      label: { show: false },
      labelLine: { show: false },
      tooltip: { show: false },
      emphasis: { disabled: true },
      data,
    });
    return [
      mark([`${radius}%`, `${radius + 1.5}%`], [
        { value: max, itemStyle: { color } },
        { value: quota - max, ...none },
      ]),
      mark(['73%', `${radius + 7}%`], [
        { value: max - tick, ...none },
        { value: tick, itemStyle: { color } },
        { value: quota - max, ...none },
      ]),
    ];
  };

  const pieOption: EChartOption = $derived({
    tooltip: {
      trigger: 'item',
      valueFormatter: (v) => humanBytes(Number(v)),
    },
    legend: { bottom: 0, textStyle: { color: '#e5e9f0' }, data: ['downloads', 'sstate', ...(quota ? ['free'] : [])] },
    series: [
      {
        name: 'Storage',
        type: 'pie',
        center: CENTER,
        radius: ['45%', '72%'],
        avoidLabelOverlap: true,
        itemStyle: { borderRadius: 4, borderColor: '#171a21', borderWidth: 2 },
        label: {
          show: true,
          formatter: (p) => `${p.name}\n${humanBytes(Number(p.value))}`,
          color: '#e5e9f0',
        },
        data: [
          slice('downloads', stats.downloads_bytes, DOWNLOADS),
          // Its label line in the muted text colour: the slice's own grey
          // vanishes against the background
          ...(quota
            ? [{ ...slice('free', free, FREE), labelLine: { show: free > 0, length: 22, lineStyle: { color: '#8b93a7' } } }]
            : []),
          slice('sstate', stats.sstate_bytes, SSTATE),
        ],
      },
      ...limitMarks(stats.downloads_max_bytes, DOWNLOADS, true, 75),
      ...limitMarks(stats.sstate_max_bytes, SSTATE, false, 78),
    ],
  });

  const totalBytes = $derived(stats.downloads_bytes + stats.sstate_bytes);
</script>

<section class="panel">
  <header>
    <h2>Storage</h2>
    <span class="muted">{humanBytes(totalBytes)}{quota ? ` of ${humanBytes(quota)}` : ''} across {humanCount(
        stats.downloads_files + stats.sstate_files,
      )} files</span>
  </header>

  <div class="chart-wrap">
    <EChart option={pieOption} height="360px" />
  </div>

  <dl class="grid">
    <div>
      <dt>downloads</dt>
      <dd>{humanBytes(stats.downloads_bytes)}</dd>
      <dd class="muted">
        {humanCount(stats.downloads_files)} files{stats.downloads_max_bytes
          ? ` · max ${humanBytes(stats.downloads_max_bytes)}`
          : ''}
      </dd>
    </div>
    <div>
      <dt>sstate</dt>
      <dd>{humanBytes(stats.sstate_bytes)}</dd>
      <dd class="muted">
        {humanCount(stats.sstate_files)} files · {humanCount(
          stats.sstate_recipes,
        )} recipes{stats.sstate_max_bytes ? ` · max ${humanBytes(stats.sstate_max_bytes)}` : ''}
      </dd>
    </div>
  </dl>
</section>

<style>
  .panel {
    background: var(--panel);
    border: 1px solid var(--panel-border);
    border-radius: 8px;
    padding: 20px;
  }

  header {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 12px;
    margin-bottom: 8px;
  }

  .chart-wrap {
    margin: 8px 0 16px;
  }

  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(180px, 1fr));
    gap: 16px;
    margin: 0;
    padding: 12px 0 0;
    border-top: 1px solid var(--panel-border);
  }

  .grid > div {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  dt {
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--fg-muted);
  }

  dd {
    margin: 0;
    font-variant-numeric: tabular-nums;
  }

  dd:first-of-type {
    font-size: 20px;
    font-weight: 600;
    color: var(--accent);
  }
</style>
