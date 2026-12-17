// Runs via stdin inside the frontend network. The controller supplies only
// application replica IPs discovered from this project's Docker network.
import { readFileSync } from 'node:fs';
import { cpus } from 'node:os';

const readings = {};
await Promise.all(
  JSON.parse(process.argv[2]).map(async ({ id, ip, port }) => {
    async function read(path) {
      const response = await fetch('http://' + ip + ':' + port + path, {
        signal: AbortSignal.timeout(4000),
        redirect: 'error',
      });
      if (!response.ok) throw Error(path + ' returned ' + response.status);
      return response.json();
    }
    [readings[id]] = await Promise.all([read('/internal/scaling-metrics'), read('/readyz')]);
  }),
);
const cpu = readFileSync('/proc/stat', 'utf8').split('\n')[0].trim().split(/\s+/).slice(1, 9).map(Number);
const mem = readFileSync('/proc/meminfo', 'utf8');
const bytes = (key) => Number(mem.match(new RegExp('^' + key + ':\\s+(\\d+)', 'm'))[1]) * 1024;
console.log(
  JSON.stringify({
    readings,
    host: {
      ticks: cpu.reduce((a, b) => a + b, 0),
      idle: cpu[3] + cpu[4],
      cpus: cpus().length,
      memory: bytes('MemTotal'),
      freeMemory: bytes('MemAvailable'),
    },
  }),
);
