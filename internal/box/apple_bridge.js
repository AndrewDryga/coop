'use strict';
// Apple publishes guest listeners to the host. Coop keeps one connection
// waiting here. Pair it with the next guest client, then replenish it.
// No agent credentials, host paths or network policy enter this process.
const net = require('node:net');
const fs = require('node:fs');
const [bridge, tasks, proxy, routes, ready] = process.argv.slice(1);
let host;
const pending = new Map();

function pair() {
  if (!host || !pending.size) return;
  const [client, kind] = pending.entries().next().value;
  pending.delete(client);
  const upstream = host;
  host = undefined;
  upstream.write(kind);
  client.on('close', () => upstream.destroy());
  upstream.on('close', () => client.destroy());
  client.pipe(upstream).pipe(client);
}

function add(kind, socket) {
  socket.on('error', () => socket.destroy());
  if (pending.size >= 128) return socket.destroy();
  pending.set(socket, kind);
  socket.on('close', () => pending.delete(socket));
  pair();
}

async function listen(address, serve) {
  const server = net.createServer({ allowHalfOpen: true, pauseOnConnect: true }, serve);
  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(address, resolve);
  });
}

async function start() {
  if (tasks) await listen(tasks, s => add('T', s));
  for (const [kind, addr] of Object.entries(JSON.parse(routes) || {})) {
    const target = typeof addr === 'number' ? {host:'127.0.0.1', port:addr} : addr;
    await listen(target, s => add(/^\d+$/.test(kind) ? Buffer.from([Number(kind)]) : kind, s));
  }
  if (proxy) await listen({host:'127.0.0.1', port:Number(proxy)}, s => add('P', s));
  await listen(bridge, s => {
    if (host) host.destroy();
    host = s;
    s.on('error', () => s.destroy());
    s.on('close', () => { if (host === s) host = undefined; });
    if (!fs.existsSync(ready)) fs.writeFileSync(ready, '', {flag:'wx'});
    pair();
  });
}
start().catch(err => { console.error('coop socket bridge:', err.message); process.exit(1); });
