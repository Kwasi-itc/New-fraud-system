export function usage(row) {
  const cpu = Number(row?.CPUPerc?.replace('%', '')) / 100;
  const match = /^([\d.]+)([kKMGT]?i?B)\s*\//.exec(row?.MemUsage);
  const units = {
    B: 1,
    kB: 1000,
    KB: 1000,
    MB: 1e6,
    GB: 1e9,
    KiB: 1024,
    MiB: 2 ** 20,
    GiB: 2 ** 30,
    TiB: 2 ** 40,
  };
  const memory = match && Number(match[1]) * units[match[2]];
  if (!Number.isFinite(cpu) || cpu < 0 || !Number.isFinite(memory)) throw Error('Missing Docker statistics');
  return { cpu, memory };
}

export function apiWindow(rows, previous, seconds) {
  const { bounds } = rows[0];
  const bins = Array(bounds.length + 1).fill(0);
  const gauges = ['capacity', 'acquired', 'active'];
  const keys = [...gauges, 'errors', 'checkouts', 'checkoutMicros', 'emptyCheckouts'];
  const total = Object.fromEntries(keys.map((k) => [k, 0]));
  let valid = seconds > 0;
  for (const r of rows) {
    if (
      !r.started ||
      !r.capacity ||
      !Array.isArray(r.bins) ||
      r.bins.length !== bins.length ||
      JSON.stringify(r.bounds) !== JSON.stringify(bounds) ||
      ![...r.bins, ...keys.map((k) => r[k])].every((n) => Number.isSafeInteger(n) && n >= 0)
    )
      throw Error('Incomplete API metrics');
    const old = previous?.[r.id];
    if (old?.started !== r.started) valid = false;
    for (const k of keys) {
      const delta = r[k] - (gauges.includes(k) ? 0 : (old?.[k] ?? 0));
      if (delta < 0) valid = false;
      total[k] += delta;
    }
    r.bins.forEach((v, i) => {
      const delta = v - (old?.bins[i] ?? 0);
      if (delta < 0) valid = false;
      bins[i] += delta;
    });
  }
  const requests = valid ? bins.reduce((a, b) => a + b, 0) : 0;
  let rank = Math.ceil(requests * 0.95);
  const index = bins.findIndex((n) => (rank -= n) <= 0);
  return {
    window: valid,
    requests,
    rps: requests ? requests / seconds : 0,
    p95: requests ? (bounds[index] ?? bounds.at(-1)) : 0,
    errors: requests ? (100 * total.errors) / requests : 0,
    active: total.active,
    checkoutMs: valid && total.checkouts ? total.checkoutMicros / total.checkouts / 1000 : 0,
    emptyCheckouts: valid ? total.emptyCheckouts : 0,
    acquired: total.acquired,
    capacity: total.capacity,
    parallelism: rows[0].parallelism,
  };
}
